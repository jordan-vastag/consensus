package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func postUserMessage(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("GMAIL_EMAIL", "")
	t.Setenv("GMAIL_APP_PASSWORD", "")
	t.Setenv("RECIPIENT_EMAIL", "")

	router := gin.New()
	router.POST("/api/user-message", NewContactHandler().SendUserMessage)

	req := httptest.NewRequest(http.MethodPost, "/api/user-message", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestSendUserMessage_HoneypotFilled_ReturnsOKWithoutSending(t *testing.T) {
	// Credentials are unset, so reaching the send path would return 500.
	w := postUserMessage(t, `{"name":"bot","message":"spam","website":"http://spam.example"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"ok"`) {
		t.Fatalf("expected ok body, got %s", w.Body.String())
	}
}

func TestSendUserMessage_HoneypotEmpty_ProceedsToSend(t *testing.T) {
	w := postUserMessage(t, `{"name":"Jane","message":"hello","website":""}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 (email not configured), got %d: %s", w.Code, w.Body.String())
	}
}

func TestSendUserMessage_HoneypotEmpty_ValidatesFields(t *testing.T) {
	w := postUserMessage(t, `{"name":"","message":"hello"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
}
