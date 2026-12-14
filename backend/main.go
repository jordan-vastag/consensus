package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"consensus/database"
	"consensus/handlers"
	"consensus/models"
	"consensus/repository"
	"consensus/telemetry"
	"consensus/websocket"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

const DB_NAME = "dev"

func generatePermalinkID() string {
	const chars = "23456789abcdefghjkmnpqrstuvwxyz"
	id := make([]byte, 10)
	for i := range id {
		id[i] = chars[rand.Intn(len(chars))]
	}
	return string(id)
}

func CORSMiddleware(allowedOrigin string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
		c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, accept, origin, Cache-Control, X-Requested-With")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PUT, DELETE")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	}
}

func main() {
	// Load .env before telemetry so OTEL_* variables can be set there.
	envErr := godotenv.Load()

	shutdownTelemetry, err := telemetry.Setup(context.Background())
	if err != nil {
		slog.Error("failed to set up telemetry", "error", err)
		os.Exit(1)
	}

	if envErr != nil {
		slog.Info("no .env file found, using environment variables")
	} else {
		slog.Info("loaded environment variables from .env")
	}

	// Stop on Ctrl-C locally and on SIGTERM from `docker stop`.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mongoURI := os.Getenv("MONGO_URI")
	if mongoURI == "" {
		slog.Warn("MONGO_URI environment variable not found. Using default value")
		mongoURI = "mongodb://localhost:27017"
	}

	if err := database.Connect(mongoURI); err != nil {
		slog.Error("failed to connect to MongoDB", "error", err)
		_ = shutdownTelemetry(context.Background())
		os.Exit(1)
	}

	allowedOrigin := os.Getenv("ALLOWED_ORIGIN")
	if allowedOrigin == "" {
		slog.Warn("ALLOWED_ORIGIN environment variable not found. Using default value")
		allowedOrigin = "http://localhost:3000"
	}

	router := gin.New()
	// Telemetry first so it sees the final status of every request,
	// including the 500 that Recovery writes after a panic.
	router.Use(telemetry.Middleware(), telemetry.Recovery())
	router.Use(CORSMiddleware(allowedOrigin))

	router.GET("/api/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"message": "pong",
		})
	})

	// Health check for uptime monitoring: healthy only if MongoDB is reachable.
	router.GET("/api/health", func(c *gin.Context) {
		pingCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if err := database.Ping(pingCtx); err != nil {
			_ = c.Error(err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	sessionRepo := repository.NewSessionRepository(DB_NAME)

	// Initialize WebSocket hub
	hub := websocket.NewHub()
	go hub.Run()

	if err := telemetry.RegisterHubMetrics(hub.Stats); err != nil {
		slog.Error("failed to register WebSocket metrics", "error", err)
	}

	hub.OnAllReady = func(sessionCode string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sessionRepo.UpdateSessionPhase(ctx, sessionCode, "voting"); err != nil {
			slog.Error("phase update failed", "session", sessionCode, "phase", "voting", "error", err)
		}
	}

	hub.OnMemberSubmitted = func(sessionCode, memberName string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sessionRepo.SetMemberSubmitted(ctx, sessionCode, memberName, true); err != nil {
			slog.Error("member submitted: update failed", "session", sessionCode, "member", memberName, "error", err)
		}
	}

	hub.OnAllSubmitted = func(sessionCode string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		session, err := sessionRepo.FindSessionByCode(ctx, sessionCode)
		if err != nil {
			slog.Error("finalize: failed to fetch session", "session", sessionCode, "error", err)
			return
		}

		choices := make([]models.Choice, len(session.Choices))
		copy(choices, session.Choices)
		rand.Shuffle(len(choices), func(i, j int) { choices[i], choices[j] = choices[j], choices[i] })

		if err := sessionRepo.SaveFinalizedChoices(ctx, sessionCode, choices); err != nil {
			slog.Error("finalize: failed to save session", "session", sessionCode, "error", err)
			return
		}

		if err := sessionRepo.UpdateSessionPhase(ctx, sessionCode, "results"); err != nil {
			slog.Error("phase update failed", "session", sessionCode, "phase", "results", "error", err)
		}

		hub.BroadcastToSession(sessionCode, struct {
			Type    string          `json:"type"`
			Phase   string          `json:"phase"`
			Ready   map[string]bool `json:"ready"`
			Choices []models.Choice `json:"choices"`
		}{
			Type:    websocket.TypePhaseChanged,
			Phase:   "results",
			Ready:   hub.GetReadyState(sessionCode),
			Choices: choices,
		})
	}

	hub.OnMemberVoted = func(sessionCode, memberName string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sessionRepo.SetMemberVoted(ctx, sessionCode, memberName, true); err != nil {
			slog.Error("member voted: update failed", "session", sessionCode, "member", memberName, "error", err)
		}
	}

	hub.OnHostDisconnected = func(sessionCode, newHostName string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sessionRepo.TransferHost(ctx, sessionCode, newHostName); err != nil {
			slog.Error("host transfer failed", "session", sessionCode, "new_host", newHostName, "error", err)
		} else {
			slog.Info("host transferred", "session", sessionCode, "new_host", newHostName)
		}
	}

	hub.OnAllVoted = func(sessionCode string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		session, err := sessionRepo.FindSessionByCode(ctx, sessionCode)
		if err != nil {
			slog.Error("ranking: failed to fetch session", "session", sessionCode, "error", err)
			return
		}

		scores := make(map[string]int)
		numChoices := len(session.FinalizedChoices)

		if session.Config.VotingMode == "ranked_choice" {
			// Borda count: rank 1 → numChoices points, rank N → 1 point
			for _, c := range session.Choices {
				for _, v := range c.Votes {
					scores[c.Title] += numChoices - v.Value + 1
				}
			}
		} else {
			// yes_no: count yes votes (value == 1)
			for _, c := range session.Choices {
				for _, v := range c.Votes {
					if v.Value == 1 {
						scores[c.Title]++
					}
				}
			}
		}

		choices := make([]models.Choice, len(session.FinalizedChoices))
		copy(choices, session.FinalizedChoices)
		for i := range choices {
			choices[i].Rank = scores[choices[i].Title]
		}
		sort.Slice(choices, func(i, j int) bool {
			if choices[i].Rank != choices[j].Rank {
				return choices[i].Rank > choices[j].Rank
			}
			return choices[i].Title < choices[j].Title
		})

		if err := sessionRepo.SaveRankedChoices(ctx, sessionCode, choices); err != nil {
			slog.Error("ranking: failed to save session", "session", sessionCode, "error", err)
			return
		}

		if err := sessionRepo.UpdateSessionPhase(ctx, sessionCode, "final"); err != nil {
			slog.Error("phase update failed", "session", sessionCode, "phase", "final", "error", err)
		}

		// Generate permalink
		permalinkID := generatePermalinkID()
		if err := sessionRepo.SetPermalink(ctx, sessionCode, permalinkID); err != nil {
			slog.Error("permalink: failed to set", "session", sessionCode, "error", err)
		}

		// Close the session
		if err := sessionRepo.CloseSession(ctx, sessionCode); err != nil {
			slog.Error("close session failed", "session", sessionCode, "error", err)
		}

		// Mark session closed so host transfer is skipped on disconnect
		hub.MarkSessionClosed(sessionCode)

		// Broadcast final phase with permalink, then disconnect all clients
		hub.BroadcastToSession(sessionCode, struct {
			Type      string          `json:"type"`
			Phase     string          `json:"phase"`
			Ready     map[string]bool `json:"ready"`
			Choices   []models.Choice `json:"choices"`
			Permalink string          `json:"permalink"`
		}{
			Type:      websocket.TypePhaseChanged,
			Phase:     "final",
			Ready:     hub.GetReadyState(sessionCode),
			Choices:   choices,
			Permalink: permalinkID,
		})

	}

	sessionHandler := handlers.NewSessionHandler(sessionRepo, hub)
	wsHandler := websocket.NewHandler(hub, sessionRepo)
	sessionRoutes := router.Group("/api/session")
	{
		sessionRoutes.POST("/", sessionHandler.CreateSession)
		sessionRoutes.GET("/", sessionHandler.GetSessions)
		sessionRoutes.POST("/:code/join", sessionHandler.JoinSession)
		sessionRoutes.POST("/:code/leave", sessionHandler.LeaveSession)
		sessionRoutes.GET("/:code", sessionHandler.GetSession)
		sessionRoutes.PUT("/:code/config", sessionHandler.UpdateSessionConfig)
		sessionRoutes.PUT("/:code/close", sessionHandler.CloseSession)

		sessionRoutes.GET("/:code/member", sessionHandler.GetMembers)
		sessionRoutes.GET("/:code/member/:name", sessionHandler.GetMember)    // TODO: convert name from path param to query param
		sessionRoutes.PUT("/:code/member/:name", sessionHandler.UpdateMember) // TODO: convert name from path param to query param
		sessionRoutes.GET("/:code/ws", wsHandler.HandleWebSocket)

		sessionRoutes.POST("/:code/member/:name/choice", sessionHandler.AddMemberChoice)
		sessionRoutes.GET("/:code/member/:name/choice", sessionHandler.GetMemberChoices)
		sessionRoutes.PUT("/:code/member/:name/choice/:title", sessionHandler.UpdateMemberChoice)
		sessionRoutes.DELETE("/:code/member/:name/choice/:title", sessionHandler.RemoveMemberChoice)
		sessionRoutes.DELETE("/:code/member/:name/choice", sessionHandler.ClearMemberChoices)
		sessionRoutes.POST("/:code/member/:name/votes", sessionHandler.SubmitMemberVotes)
	}

	router.GET("/api/results/:id", sessionHandler.GetResultsByPermalink)

	contactHandler := handlers.NewContactHandler()
	router.POST("/api/user-message", contactHandler.SendUserMessage)

	integrationHandler := handlers.NewIntegrationHandler()
	integrationRoutes := router.Group("/api/integrations")
	{
		integrationRoutes.GET("/tmdb/search", integrationHandler.SearchTMDB)
	}

	srv := &http.Server{
		Addr:              ":8080",
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		slog.Info("server listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server failed", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down")

	// `docker stop` sends SIGKILL after 10s; leave room for each step.
	serverCtx, cancelServer := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelServer()
	if err := srv.Shutdown(serverCtx); err != nil {
		slog.Error("server shutdown failed", "error", err)
	}

	database.Close()

	telemetryCtx, cancelTelemetry := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelTelemetry()
	if err := shutdownTelemetry(telemetryCtx); err != nil {
		// The OTLP pipeline may be what failed, so write straight to stderr.
		os.Stderr.WriteString("telemetry shutdown failed: " + err.Error() + "\n")
	}
}
