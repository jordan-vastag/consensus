package telemetry

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
)

// Bucket boundaries recommended by the OpenTelemetry HTTP semantic conventions.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

// Routes polled by uptime checks. Successful requests to them are not
// access-logged, so the checks don't drown out real traffic in the logs.
var quietRoutes = map[string]bool{
	"/api/health": true,
	"/api/ping":   true,
}

// Middleware records the http.server.request.duration histogram (request
// rate, error rate and latency all derive from it) and writes one access log
// line per request. Register it before every other middleware so it observes
// the final status code, including the 500 written by Recovery.
//
// WebSocket upgrades are skipped: their "duration" is the lifetime of the
// connection, which would swamp the latency distribution. Connection counts
// are reported by RegisterHubMetrics instead.
func Middleware() gin.HandlerFunc {
	duration, err := otel.Meter(scopeName).Float64Histogram(
		"http.server.request.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP server requests."),
		metric.WithExplicitBucketBoundaries(durationBuckets...),
	)
	if err != nil {
		otel.Handle(err)
	}

	return func(c *gin.Context) {
		if isWebSocketUpgrade(c.Request) {
			c.Next()
			return
		}

		start := time.Now()
		c.Next()
		elapsed := time.Since(start)

		status := c.Writer.Status()
		method := normalizeMethod(c.Request.Method)
		// FullPath is the route template (/api/session/:code), keeping label
		// cardinality bounded. It is empty for unmatched paths, which per the
		// semantic conventions are recorded without a route.
		route := c.FullPath()

		attrs := []attribute.KeyValue{
			semconv.HTTPRequestMethodKey.String(method),
			semconv.HTTPResponseStatusCode(status),
		}
		if route != "" {
			attrs = append(attrs, semconv.HTTPRoute(route))
		}
		duration.Record(c.Request.Context(), elapsed.Seconds(), metric.WithAttributes(attrs...))

		level := slog.LevelInfo
		switch {
		case status >= 500:
			level = slog.LevelError
		case status >= 400:
			level = slog.LevelWarn
		case quietRoutes[route]:
			return
		}

		logAttrs := []slog.Attr{
			slog.String("http.request.method", method),
			slog.String("url.path", c.Request.URL.Path),
			slog.Int("http.response.status_code", status),
			slog.Float64("duration_ms", float64(elapsed.Microseconds())/1000),
			slog.String("client.address", c.ClientIP()),
		}
		if route != "" {
			logAttrs = append(logAttrs, slog.String("http.route", route))
		}
		if len(c.Errors) > 0 {
			logAttrs = append(logAttrs, slog.String("error", c.Errors.String()))
		}
		slog.LogAttrs(c.Request.Context(), level, "http request", logAttrs...)
	}
}

// Recovery turns a handler panic into a 500 response and an error log
// that carries the stack trace.
func Recovery() gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, recovered any) {
		slog.ErrorContext(c.Request.Context(), "panic recovered",
			"panic", recovered,
			"http.route", c.FullPath(),
			"url.path", c.Request.URL.Path,
			"stack", string(debug.Stack()),
		)
		c.AbortWithStatus(http.StatusInternalServerError)
	})
}

// RegisterHubMetrics reports the number of live WebSocket sessions and
// connections. stats is called once per metric export and must be safe for
// concurrent use.
func RegisterHubMetrics(stats func() (sessions, connections int)) error {
	meter := otel.Meter(scopeName)

	sessions, err := meter.Int64ObservableGauge(
		"consensus.websocket.sessions",
		metric.WithUnit("{session}"),
		metric.WithDescription("Sessions with at least one connected WebSocket client."),
	)
	if err != nil {
		return err
	}
	connections, err := meter.Int64ObservableGauge(
		"consensus.websocket.connections",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Open WebSocket connections."),
	)
	if err != nil {
		return err
	}

	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s, c := stats()
		o.ObserveInt64(sessions, int64(s))
		o.ObserveInt64(connections, int64(c))
		return nil
	}, sessions, connections)
	return err
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// normalizeMethod maps non-standard methods to _OTHER, as the semantic
// conventions require, so arbitrary methods can't inflate cardinality.
func normalizeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return "_OTHER"
}
