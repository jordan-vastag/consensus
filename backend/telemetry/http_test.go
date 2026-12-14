package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// setup installs a manual metric reader and captures JSON logs. It mutates
// global state, so tests in this package must not run in parallel.
func setup(t *testing.T) (*sdkmetric.ManualReader, *bytes.Buffer) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	reader := sdkmetric.NewManualReader()
	prevMP := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	var logs bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	t.Cleanup(func() {
		otel.SetMeterProvider(prevMP)
		slog.SetDefault(prevLogger)
	})
	return reader, &logs
}

func newRouter() *gin.Engine {
	r := gin.New()
	r.Use(Middleware(), Recovery())
	r.GET("/api/health", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/api/session/:code", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/api/boom", func(c *gin.Context) { panic("kaboom") })
	r.GET("/api/session/:code/ws", func(c *gin.Context) { c.Status(http.StatusSwitchingProtocols) })
	return r
}

func serve(r *gin.Engine, method, path string, header http.Header) int {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// durationPoints returns the http.server.request.duration data points.
func durationPoints(t *testing.T, reader *sdkmetric.ManualReader) []metricdata.HistogramDataPoint[float64] {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "http.server.request.duration" {
				return m.Data.(metricdata.Histogram[float64]).DataPoints
			}
		}
	}
	return nil
}

func findPoint(points []metricdata.HistogramDataPoint[float64], route string, status int) *metricdata.HistogramDataPoint[float64] {
	for i, p := range points {
		r, hasRoute := p.Attributes.Value("http.route")
		s, _ := p.Attributes.Value("http.response.status_code")
		if s.AsInt64() != int64(status) {
			continue
		}
		if (route == "" && !hasRoute) || (hasRoute && r.AsString() == route) {
			return &points[i]
		}
	}
	return nil
}

type logLine map[string]any

func parseLogs(t *testing.T, buf *bytes.Buffer) []logLine {
	t.Helper()
	var lines []logLine
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if raw == "" {
			continue
		}
		var l logLine
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatalf("bad log line %q: %v", raw, err)
		}
		lines = append(lines, l)
	}
	return lines
}

func TestMiddlewareRecordsRouteTemplateAndStatus(t *testing.T) {
	reader, _ := setup(t)
	r := newRouter()

	serve(r, http.MethodGet, "/api/session/abc123", nil)
	serve(r, http.MethodGet, "/api/session/xyz789", nil)

	p := findPoint(durationPoints(t, reader), "/api/session/:code", 200)
	if p == nil {
		t.Fatal("no data point for route template /api/session/:code")
	}
	if p.Count != 2 {
		t.Errorf("count = %d, want 2 (both session codes share one series)", p.Count)
	}
	if m, _ := p.Attributes.Value("http.request.method"); m.AsString() != "GET" {
		t.Errorf("method = %q, want GET", m.AsString())
	}
}

func TestMiddlewareRecordsPanicAsServerError(t *testing.T) {
	reader, logs := setup(t)
	r := newRouter()

	if code := serve(r, http.MethodGet, "/api/boom", nil); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}

	if findPoint(durationPoints(t, reader), "/api/boom", 500) == nil {
		t.Error("panic was not recorded as a 500")
	}

	var sawPanic, sawAccess bool
	for _, l := range parseLogs(t, logs) {
		switch l["msg"] {
		case "panic recovered":
			sawPanic = true
			if l["level"] != "ERROR" || !strings.Contains(l["stack"].(string), "goroutine") {
				t.Errorf("panic log missing ERROR level or stack: %v", l)
			}
		case "http request":
			sawAccess = true
			if l["level"] != "ERROR" {
				t.Errorf("access log level = %v, want ERROR for a 500", l["level"])
			}
		}
	}
	if !sawPanic || !sawAccess {
		t.Errorf("panic log: %v, access log: %v; want both", sawPanic, sawAccess)
	}
}

func TestMiddlewareUnmatchedRouteHasNoRouteAttribute(t *testing.T) {
	reader, logs := setup(t)
	r := newRouter()

	serve(r, http.MethodGet, "/wp-login.php", nil)

	if findPoint(durationPoints(t, reader), "", 404) == nil {
		t.Error("404 for an unmatched path should be recorded without http.route")
	}
	lines := parseLogs(t, logs)
	if len(lines) != 1 || lines[0]["level"] != "WARN" {
		t.Errorf("want one WARN access log, got %v", lines)
	}
	if _, ok := lines[0]["http.route"]; ok {
		t.Error("access log for unmatched path should omit http.route")
	}
}

func TestMiddlewareNormalizesUnknownMethods(t *testing.T) {
	reader, _ := setup(t)
	r := newRouter()

	serve(r, "PROPFIND", "/api/health", nil)

	for _, p := range durationPoints(t, reader) {
		if m, _ := p.Attributes.Value("http.request.method"); m.AsString() != "_OTHER" {
			t.Errorf("method = %q, want _OTHER", m.AsString())
		}
	}
}

func TestMiddlewareSkipsWebSocketUpgrades(t *testing.T) {
	reader, logs := setup(t)
	r := newRouter()

	serve(r, http.MethodGet, "/api/session/abc/ws", http.Header{"Upgrade": {"websocket"}})

	if n := len(durationPoints(t, reader)); n != 0 {
		t.Errorf("recorded %d data points for a WebSocket upgrade, want 0", n)
	}
	if logs.Len() != 0 {
		t.Errorf("unexpected access log for WebSocket upgrade: %s", logs)
	}
}

func TestMiddlewareQuietRoutesLogOnlyFailures(t *testing.T) {
	reader, logs := setup(t)
	r := newRouter()

	serve(r, http.MethodGet, "/api/health", nil)

	if logs.Len() != 0 {
		t.Errorf("successful health check was logged: %s", logs)
	}
	if findPoint(durationPoints(t, reader), "/api/health", 200) == nil {
		t.Error("health check should still be counted in metrics")
	}
}

func TestRegisterHubMetrics(t *testing.T) {
	reader, _ := setup(t)

	if err := RegisterHubMetrics(func() (int, int) { return 2, 5 }); err != nil {
		t.Fatal(err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && len(g.DataPoints) == 1 {
				got[m.Name] = g.DataPoints[0].Value
			}
		}
	}
	if got["consensus.websocket.sessions"] != 2 || got["consensus.websocket.connections"] != 5 {
		t.Errorf("gauges = %v, want sessions=2 connections=5", got)
	}
}

func TestFanoutHandlerSendsToEachEnabledHandler(t *testing.T) {
	var info, warn bytes.Buffer
	logger := slog.New(fanoutHandler{
		slog.NewTextHandler(&info, &slog.HandlerOptions{Level: slog.LevelInfo}),
		slog.NewTextHandler(&warn, &slog.HandlerOptions{Level: slog.LevelWarn}),
	}).With("k", "v")

	logger.Info("hello")
	logger.Warn("uh oh")

	if !strings.Contains(info.String(), "hello") || !strings.Contains(info.String(), "uh oh") {
		t.Errorf("info handler got %q, want both records", info.String())
	}
	if strings.Contains(warn.String(), "hello") || !strings.Contains(warn.String(), "uh oh") {
		t.Errorf("warn handler got %q, want only the warning", warn.String())
	}
	if !strings.Contains(warn.String(), "k=v") {
		t.Errorf("WithAttrs not propagated: %q", warn.String())
	}
}
