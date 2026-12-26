package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
)

// stubHealthProvider با Embed کردن provider.Provider فقط متدهای لازم برای تست سلامت را پیاده می‌کند.
type stubHealthProvider struct {
	provider.Provider
	name      string
	healthErr error
}

func (s *stubHealthProvider) Name() string                 { return s.name }
func (s *stubHealthProvider) Health(context.Context) error { return s.healthErr }

func TestHealthz_SuccessAndRequestID(t *testing.T) {
	reg := provider.NewRegistry()
	if err := reg.Register(&stubHealthProvider{name: "proxmox", healthErr: nil}); err != nil {
		t.Fatalf("register failed: %v", err)
	}

	var logBuf bytes.Buffer
	srv := NewServer(&config.Config{}, reg, config.NewLogger("info", &logBuf))

	req := httptest.NewRequest(http.MethodGet, "/v1/healthz", nil)
	req.Header.Set("X-Request-Id", "req-custom-123")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body: %s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Request-Id"); got != "req-custom-123" {
		t.Fatalf("expected X-Request-Id header req-custom-123, got %q", got)
	}

	var env Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if env.Status != "succeeded" || env.RequestID != "req-custom-123" {
		t.Fatalf("unexpected envelope: %+v", env)
	}
}

func TestHealthz_UnhealthyProviderAndAutoRequestID(t *testing.T) {
	reg := provider.NewRegistry()
	_ = reg.Register(&stubHealthProvider{name: "proxmox", healthErr: nil})
	_ = reg.Register(&stubHealthProvider{name: "esxi", healthErr: errors.New("connection refused")})

	var logBuf bytes.Buffer
	srv := NewServer(&config.Config{}, reg, config.NewLogger("info", &logBuf))

	req := httptest.NewRequest(http.MethodGet, "/v1/healthz", nil)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d (body: %s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatal("expected auto-generated X-Request-Id header")
	}

	var env Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if env.Status != "failed" || env.Error == nil || env.Error.Code != provider.ErrProviderUnavailable {
		t.Fatalf("expected PROVIDER_UNAVAILABLE error, got %+v", env)
	}
}