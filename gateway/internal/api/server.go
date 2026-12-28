package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
)

type ctxKey string

const requestIDCtxKey ctxKey = "request_id"

// Server لایهٔ HTTP سرویس Gateway است که مسیرها و میدل‌ورها را مدیریت می‌کند.
type Server struct {
	cfg      *config.Config
	registry *provider.Registry
	logger   *slog.Logger
	mux      *http.ServeMux
}

// NewServer سرور HTTP را با تزریق وابستگی‌ها (Dependency Injection) می‌سازد.
func NewServer(cfg *config.Config, registry *provider.Registry, logger *slog.Logger) *Server {
	s := &Server{
		cfg:      cfg,
		registry: registry,
		logger:   logger,
		mux:      http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /v1/healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /v1/{provider}/vms", s.handleListVMs)
	s.mux.HandleFunc("GET /v1/{provider}/vms/{id}", s.handleGetVM)
	s.mux.HandleFunc("POST /v1/{provider}/vms/{id}/power", s.handlePower)
}

// handleListVMs لیست VMهای هایپروایزر انتخاب‌شده را برمی‌گرداند (سطح خطر L0).
func (s *Server) handleListVMs(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	vms, err := p.ListVMs(ctx)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	writeSuccess(w, http.StatusOK, reqID, map[string]any{"vms": vms}, "", time.Since(start).Milliseconds())
}

// handleGetVM جزئیات یک VM خاص را با شناسهٔ استاندارد برمی‌گرداند (سطح خطر L0).
func (s *Server) handleGetVM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	vm, err := p.GetVM(ctx, vmID)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	writeSuccess(w, http.StatusOK, reqID, map[string]any{"vm": vm}, "", time.Since(start).Milliseconds())
}

// Handler زنجیرهٔ کامل میدل‌ورها را دور ServeMux می‌پیچد.
func (s *Server) Handler() http.Handler {
	return s.requestIDMiddleware(
		s.recoverMiddleware(
			s.loggingMiddleware(s.mux),
		),
	)
}

// handleHealthz سلامت خود Gateway و تک‌تک Providerهای ثبت‌شده را بررسی می‌کند.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())

	providersStatus := make(map[string]string)
	allHealthy := true

	for _, name := range s.registry.List() {
		p, err := s.registry.Get(name)
		if err != nil {
			providersStatus[name] = "unavailable"
			allHealthy = false
			continue
		}

		// Timeout کوتاه ۵ ثانیه‌ای تا یک هایپروایزر خاموش کل /healthz را معطل نکند
		checkCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		err = p.Health(checkCtx)
		cancel()

		if err != nil {
			s.logger.Warn("provider health check failed",
				"request_id", reqID,
				"provider", name,
				"error", err,
			)
			providersStatus[name] = "unavailable"
			allHealthy = false
		} else {
			providersStatus[name] = "ok"
		}
	}

	result := map[string]any{
		"gateway":   "ok",
		"providers": providersStatus,
	}
	durationMS := time.Since(start).Milliseconds()

	if !allHealthy {
		err := provider.NewError(
			provider.ErrProviderUnavailable,
			"one or more providers are unhealthy",
			true,
			nil,
		)
		writeError(w, reqID, err, result, durationMS)
		return
	}

	writeSuccess(w, http.StatusOK, reqID, result, "", durationMS)
}

// requestIDMiddleware هدر X-Request-Id را از کلاینت می‌خواند یا در نبود آن یک شناسهٔ جدید می‌سازد.
func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if reqID == "" {
			reqID = generateRequestID()
		}
		w.Header().Set("X-Request-Id", reqID)
		ctx := context.WithValue(r.Context(), requestIDCtxKey, reqID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// recoverMiddleware جلوی کرش شدن کل سرویس هنگام Panic غیرمنتظره را می‌گیرد.
func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				reqID := RequestIDFromContext(r.Context())
				s.logger.Error("panic recovered in http handler",
					"request_id", reqID,
					"method", r.Method,
					"path", r.URL.Path,
					"panic", rec,
				)
				writeError(w, reqID, provider.NewError(provider.ErrInternal, "internal server error", false, nil), nil, 0)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// statusRecorder کد HTTP نوشته‌شده توسط هندلر را برای ثبت در لاگ ذخیره می‌کند.
type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.statusCode = code
	sr.ResponseWriter.WriteHeader(code)
}

// loggingMiddleware هر درخواست HTTP را همراه با request_id، کد پاسخ و زمان اجرا لاگ می‌کند.
func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(rec, r)

		s.logger.Info("http request completed",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.statusCode,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

// RequestIDFromContext شناسهٔ درخواست را از Context استخراج می‌کند.
func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDCtxKey).(string); ok {
		return v
	}
	return ""
}

func generateRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req-fallback"
	}
	return hex.EncodeToString(b[:])
}

type powerRequest struct {
	Action provider.PowerAction `json:"action"`
}

func (s *Server) opTimeout() time.Duration {
	if s.cfg != nil && s.cfg.Server.DefaultTimeout > 0 {
		return s.cfg.Server.DefaultTimeout
	}
	return 120 * time.Second
}

// handlePower عملیات تغییر وضعیت توان VM را اجرا می‌کند (POST /v1/{provider}/vms/{id}/power).
func (s *Server) handlePower(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	var body powerRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, reqID, provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err), nil, time.Since(start).Milliseconds())
		return
	}

	switch body.Action {
	case provider.ActionStart, provider.ActionShutdown, provider.ActionStop, provider.ActionReboot:
		// معتبر
	default:
		writeError(w, reqID, provider.NewError(provider.ErrPolicyDenied, "action must be one of: start, shutdown, stop, reboot", false, nil), nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.Power(ctx, vmID, body.Action)
	if err != nil {
		s.logger.Warn("provider power operation failed",
			"request_id", reqID,
			"provider", provName,
			"vm_id", vmID,
			"action", body.Action,
			"error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	writeOpResult(w, reqID, res, time.Since(start).Milliseconds())
}
