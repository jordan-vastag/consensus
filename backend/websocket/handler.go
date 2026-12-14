package websocket

import (
	"consensus/repository"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		// TODO: restrict to allowed origins in production
		return true
	},
}

type Handler struct {
	hub  *Hub
	repo *repository.SessionRepository
}

func NewHandler(hub *Hub, repo *repository.SessionRepository) *Handler {
	return &Handler{
		hub:  hub,
		repo: repo,
	}
}

// HandleWebSocket handles GET /api/session/:code/ws?name=memberName
func (h *Handler) HandleWebSocket(c *gin.Context) {
	sessionCode := strings.ToLower(c.Param("code"))
	memberName := c.Query("name")

	if memberName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name query parameter required"})
		return
	}

	// Validate session exists and is active
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	session, err := h.repo.FindSessionByCode(ctx, sessionCode)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}

	if !session.ClosedAt.IsZero() {
		c.JSON(http.StatusGone, gin.H{"error": "session is closed"})
		return
	}

	// Validate member is in session and get their status
	var memberInfo *struct {
		found     bool
		host      bool
		submitted bool
		voted     bool
	}
	for _, member := range session.Members {
		if member.Name == memberName {
			memberInfo = &struct {
				found     bool
				host      bool
				submitted bool
				voted     bool
			}{found: true, host: member.Host, submitted: member.Submitted, voted: member.Voted}
			break
		}
	}

	if memberInfo == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "member not in session"})
		return
	}

	// Upgrade to WebSocket
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		slog.Warn("websocket: upgrade failed", "session", sessionCode, "error", err)
		return
	}

	client := NewClient(h.hub, conn, sessionCode, memberName)
	client.host = memberInfo.host
	client.submitted = memberInfo.submitted
	client.voted = memberInfo.voted
	h.hub.Register(client)

	// Send currently connected users to the newly connected client
	// Note: Registration is async, so we need to ensure current user is included
	connectedMembers := h.hub.GetConnectedMembers(sessionCode)
	// Ensure the current member is in the list (in case registration hasn't completed yet)
	found := false
	for _, m := range connectedMembers {
		if m == memberName {
			found = true
			break
		}
	}
	if !found {
		connectedMembers = append(connectedMembers, memberName)
	}
	syncMsg := ConnectedUsersMsg{
		Type:    TypeConnectedUsers,
		Members: connectedMembers,
	}
	if data, err := json.Marshal(syncMsg); err == nil {
		client.send <- data
	}

	// Broadcast member joined to other clients in the session
	h.hub.BroadcastToSession(sessionCode, MemberJoinedMsg{
		Type:       TypeMemberJoined,
		MemberName: memberName,
		Host:       memberInfo.host,
	})

	// Start pumps
	go client.writePump()
	go client.readPump()
}
