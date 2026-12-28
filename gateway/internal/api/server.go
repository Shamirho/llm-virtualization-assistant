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
	s.mux.HandleFunc("PATCH /v1/{provider}/vms/{id}/resources", s.handleReconfigure)
	s.mux.HandleFunc("GET /v1/{provider}/vms/{id}/snapshots", s.handleListSnapshots)
	s.mux.HandleFunc("POST /v1/{provider}/vms/{id}/snapshots", s.handleCreateSnapshot)
	// در Go 1.22 وایلدکارد باید کل بخش بین دو اسلش را بگیرد؛ پس {action} را گرفته و پسوند :revert را چک می‌کنیم.
	s.mux.HandleFunc("POST /v1/{provider}/vms/{id}/snapshots/{action}", s.handleSnapshotAction)
	s.mux.HandleFunc("DELETE /v1/{provider}/vms/{id}/snapshots/{name}", s.handleDeleteSnapshot)

	s.mux.HandleFunc("POST /v1/{provider}/vms:clone", s.handleCloneVM)
	s.mux.HandleFunc("DELETE /v1/{provider}/vms/{id}", s.handleDeleteVM)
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

// handleReconfigure تغییر CPU و/یا RAM را اجرا می‌کند (PATCH /v1/{provider}/vms/{id}/resources).
func (s *Server) handleReconfigure(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	var spec provider.ResourceSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeError(w, reqID, provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err), nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.Reconfigure(ctx, vmID, spec)
	if err != nil {
		s.logger.Warn("provider reconfigure failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}
	writeOpResult(w, reqID, res, time.Since(start).Milliseconds())
}

// handleListSnapshots لیست اسنپ‌شات‌های VM را برمی‌گرداند (GET /v1/{provider}/vms/{id}/snapshots).
func (s *Server) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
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

	snaps, err := p.ListSnapshots(ctx, vmID)
	if err != nil {
		s.logger.Warn("provider list snapshots failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}
	writeSuccess(w, http.StatusOK, reqID, map[string]any{"snapshots": snaps}, "", time.Since(start).Milliseconds())
}

// handleCreateSnapshot اسنپ‌شات جدید می‌سازد (POST /v1/{provider}/vms/{id}/snapshots).
func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	var req provider.SnapshotRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, reqID, provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err), nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.CreateSnapshot(ctx, vmID, req)
	if err != nil {
		s.logger.Warn("provider create snapshot failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "snapshot", req.Name, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}
	writeOpResult(w, reqID, res, time.Since(start).Milliseconds())
}

// handleSnapshotAction مسیر POST /v1/{provider}/vms/{id}/snapshots/{name}:revert را پردازش می‌کند.
func (s *Server) handleSnapshotAction(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")
	action := r.PathValue("action")

	if !strings.HasSuffix(action, ":revert") {
		writeError(w, reqID, provider.NewError(provider.ErrPolicyDenied, "unsupported snapshot action (expected {name}:revert)", false, nil), nil, time.Since(start).Milliseconds())
		return
	}
	snapName := strings.TrimSuffix(action, ":revert")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.RevertSnapshot(ctx, vmID, snapName)
	if err != nil {
		s.logger.Warn("provider revert snapshot failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "snapshot", snapName, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}
	writeOpResult(w, reqID, res, time.Since(start).Milliseconds())
}

// handleDeleteSnapshot یک اسنپ‌شات را حذف می‌کند (DELETE /v1/{provider}/vms/{id}/snapshots/{name}).
func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")
	snapName := r.PathValue("name")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.DeleteSnapshot(ctx, vmID, snapName)
	if err != nil {
		s.logger.Warn("provider delete snapshot failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "snapshot", snapName, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}
	writeOpResult(w, reqID, res, time.Since(start).Milliseconds())
}

func (s *Server) cloneTimeout() time.Duration {
	if s.cfg != nil && s.cfg.Server.CloneTimeout > 0 {
		return s.cfg.Server.CloneTimeout
	}
	return 300 * time.Second
}

// handleCloneVM کلون از Template را با Timeout سیصد ثانیه اجرا می‌کند (POST /v1/{provider}/vms:clone).
func (s *Server) handleCloneVM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	var req provider.CloneRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, reqID, provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err), nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cloneTimeout())
	defer cancel()

	res, err := p.CloneVM(ctx, req)
	if err != nil {
		s.logger.Warn("provider clone vm failed",
			"request_id", reqID, "provider", provName, "template", req.Template, "name", req.Name, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	writeOpResultStatus(w, http.StatusCreated, reqID, res, time.Since(start).Milliseconds())
}

// handleDeleteVM یک ماشین مجازی خاموش را حذف می‌کند (DELETE /v1/{provider}/vms/{id}).
func (s *Server) handleDeleteVM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	p, err := s.registry.Get(provName)
	if err != nil {
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.DeleteVM(ctx, vmID)
	if err != nil {
		s.logger.Warn("provider delete vm failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "error", err,
		)
		writeError(w, reqID, err, nil, time.Since(start).Milliseconds())
		return
	}

	writeOpResult(w, reqID, res, time.Since(start).Milliseconds())
}
