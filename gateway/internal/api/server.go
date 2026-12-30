package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"vm-assistant/gateway/internal/audit"
	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/policy"
	"vm-assistant/gateway/internal/provider"
)

type ctxKey string

const requestIDCtxKey ctxKey = "request_id"

// Server لایهٔ HTTP سرویس Gateway است که مسیرها، امنیت، Policy و Audit را هماهنگ می‌کند.
type Server struct {
	cfg      *config.Config
	registry *provider.Registry
	policy   *policy.Engine
	audit    *audit.Logger
	logger   *slog.Logger
	mux      *http.ServeMux
}

// NewServer سرور HTTP را همراه با موتور Policy و Audit Logger می‌سازد.
func NewServer(cfg *config.Config, registry *provider.Registry, logger *slog.Logger) *Server {
	var auditLogger *audit.Logger
	if cfg != nil && strings.TrimSpace(cfg.Server.AuditLogPath) != "" {
		al, err := audit.NewFileLogger(cfg.Server.AuditLogPath)
		if err != nil {
			logger.Error("failed to open audit log file, falling back to discard", "path", cfg.Server.AuditLogPath, "error", err)
			auditLogger = audit.NewWriterLogger(io.Discard)
		} else {
			auditLogger = al
		}
	} else {
		auditLogger = audit.NewWriterLogger(io.Discard)
	}

	s := &Server{
		cfg:      cfg,
		registry: registry,
		policy:   policy.NewEngine(cfg),
		audit:    auditLogger,
		logger:   logger,
		mux:      http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// SetAuditLogger در تست‌های واحد اجازه می‌دهد خروجی Audit را داخل یک Buffer بررسی کنیم.
func (s *Server) SetAuditLogger(a *audit.Logger) {
	if a != nil {
		s.audit = a
	}
}

// Close فایل Audit را هنگام خاموشی سرور به‌صورت تمیز می‌بندد.
func (s *Server) Close() error {
	if s.audit != nil {
		return s.audit.Close()
	}
	return nil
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

// Handler زنجیرهٔ کامل میدل‌ورها را دور ServeMux می‌پیچد.
func (s *Server) Handler() http.Handler {
	return s.requestIDMiddleware(
		s.recoverMiddleware(
			s.loggingMiddleware(
				s.authMiddleware(s.mux),
			),
		),
	)
}

// authMiddleware توکن سرویس به سرویس (Bearer) را برای همهٔ مسیرها به‌جز /v1/healthz بررسی می‌کند.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		reqID := RequestIDFromContext(r.Context())
		if s.cfg == nil || s.cfg.Security.ServiceToken.IsEmpty() {
			err := provider.NewError(provider.ErrAuthFailed, "service token is not configured", false, nil)
			s.recordAudit(reqID, actorHeader(r), "", "auth", "", "", nil, "denied", err, "", 0)
			writeError(w, reqID, err, nil, 0)
			return
		}

		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(authHeader, prefix) {
			err := provider.NewError(provider.ErrAuthFailed, "missing or invalid Authorization Bearer token", false, nil)
			s.recordAudit(reqID, actorHeader(r), "", "auth", "", "", nil, "denied", err, "", 0)
			writeError(w, reqID, err, nil, 0)
			return
		}

		provided := strings.TrimSpace(strings.TrimPrefix(authHeader, prefix))
		expected := s.cfg.Security.ServiceToken.Value()
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			err := provider.NewError(provider.ErrAuthFailed, "invalid service bearer token", false, nil)
			s.recordAudit(reqID, actorHeader(r), "", "auth", "", "", nil, "denied", err, "", 0)
			writeError(w, reqID, err, nil, 0)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func actorHeader(r *http.Request) string {
	if a := strings.TrimSpace(r.Header.Get("X-Actor")); a != "" {
		return a
	}
	return "service"
}

func (s *Server) recordAudit(
	reqID, actor, provName, op, targetID, planHash string,
	params map[string]any,
	status string,
	err error,
	taskID string,
	durationMS int64,
) {
	var errCode string
	if err != nil {
		if pe, ok := provider.AsProviderError(err); ok {
			errCode = string(pe.Code)
		} else {
			errCode = string(provider.ErrInternal)
		}
	}
	_ = s.audit.Log(audit.Record{
		RequestID:      reqID,
		Actor:          actor,
		Provider:       provName,
		Op:             op,
		TargetID:       targetID,
		PlanHash:       planHash,
		Params:         params,
		Status:         status,
		ErrorCode:      errCode,
		ProviderTaskID: taskID,
		DurationMS:     durationMS,
	})
}

func opResultStatus(res *provider.OpResult) (string, string) {
	if res == nil {
		return string(provider.OpSucceeded), ""
	}
	if res.State == provider.OpPending {
		return string(provider.OpPending), res.TaskID
	}
	return string(provider.OpSucceeded), res.TaskID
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

// handleListVMs لیست VMهای هایپروایزر انتخاب‌شده را برمی‌گرداند (سطح خطر L0).
func (s *Server) handleListVMs(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:            "list_vms",
		Provider:      provName,
		ActorFallback: actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "list_vms", "", "", nil, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "list_vms", "", dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	vms, err := p.ListVMs(ctx)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.recordAudit(reqID, dec.Actor, provName, "list_vms", "", dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	s.recordAudit(reqID, dec.Actor, provName, "list_vms", "", dec.PlanHash, nil, "succeeded", nil, "", dur)
	writeSuccess(w, http.StatusOK, reqID, map[string]any{"vms": vms}, "", dur)
}

// handleGetVM جزئیات یک VM خاص را با شناسهٔ استاندارد برمی‌گرداند (سطح خطر L0).
func (s *Server) handleGetVM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:            "get_vm",
		Provider:      provName,
		TargetID:      vmID,
		ActorFallback: actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "get_vm", vmID, "", nil, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "get_vm", vmID, dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	vm, err := p.GetVM(ctx, vmID)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.recordAudit(reqID, dec.Actor, provName, "get_vm", vmID, dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	s.recordAudit(reqID, dec.Actor, provName, "get_vm", vmID, dec.PlanHash, nil, "succeeded", nil, "", dur)
	writeSuccess(w, http.StatusOK, reqID, map[string]any{"vm": vm}, "", dur)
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

type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.statusCode = code
	sr.ResponseWriter.WriteHeader(code)
}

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

func (s *Server) cloneTimeout() time.Duration {
	if s.cfg != nil && s.cfg.Server.CloneTimeout > 0 {
		return s.cfg.Server.CloneTimeout
	}
	return 300 * time.Second
}

// handlePower عملیات تغییر وضعیت توان VM را اجرا می‌کند (POST /v1/{provider}/vms/{id}/power).
func (s *Server) handlePower(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	var body powerRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		dur := time.Since(start).Milliseconds()
		perr := provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err)
		s.recordAudit(reqID, actorHeader(r), provName, "power", vmID, "", nil, "denied", perr, "", dur)
		writeError(w, reqID, perr, nil, dur)
		return
	}

	var opName string
	switch body.Action {
	case provider.ActionStart:
		opName = "power_start"
	case provider.ActionShutdown:
		opName = "power_shutdown"
	case provider.ActionStop:
		opName = "power_stop"
	case provider.ActionReboot:
		opName = "power_reboot"
	default:
		dur := time.Since(start).Milliseconds()
		perr := provider.NewError(provider.ErrPolicyDenied, "action must be one of: start, shutdown, stop, reboot", false, nil)
		s.recordAudit(reqID, actorHeader(r), provName, "power", vmID, "", map[string]any{"action": body.Action}, "denied", perr, "", dur)
		writeError(w, reqID, perr, nil, dur)
		return
	}

	params := map[string]any{"action": string(body.Action)}
	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             opName,
		Provider:       provName,
		TargetID:       vmID,
		Params:         params,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, opName, vmID, r.Header.Get("X-Plan-Hash"), params, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, opName, vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.Power(ctx, vmID, body.Action)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider power operation failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "action", body.Action, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, opName, vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, opName, vmID, dec.PlanHash, params, st, nil, taskID, dur)
	writeOpResult(w, reqID, res, dur)
}

// handleReconfigure تغییر CPU و/یا RAM را اجرا می‌کند (PATCH /v1/{provider}/vms/{id}/resources).
func (s *Server) handleReconfigure(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	var spec provider.ResourceSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		dur := time.Since(start).Milliseconds()
		perr := provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err)
		s.recordAudit(reqID, actorHeader(r), provName, "reconfigure_vm", vmID, "", nil, "denied", perr, "", dur)
		writeError(w, reqID, perr, nil, dur)
		return
	}

	params := resourceSpecToMap(spec)
	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             "reconfigure_vm",
		Provider:       provName,
		TargetID:       vmID,
		Params:         params,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
		CPU:            spec.CPU,
		RAMMB:          spec.RAMMB,
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "reconfigure_vm", vmID, r.Header.Get("X-Plan-Hash"), params, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "reconfigure_vm", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.Reconfigure(ctx, vmID, spec)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider reconfigure failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "reconfigure_vm", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, "reconfigure_vm", vmID, dec.PlanHash, params, st, nil, taskID, dur)
	writeOpResult(w, reqID, res, dur)
}

// handleListSnapshots لیست اسنپ‌شات‌های VM را برمی‌گرداند (GET /v1/{provider}/vms/{id}/snapshots).
func (s *Server) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:            "list_snapshots",
		Provider:      provName,
		TargetID:      vmID,
		ActorFallback: actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "list_snapshots", vmID, "", nil, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "list_snapshots", vmID, dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	snaps, err := p.ListSnapshots(ctx, vmID)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider list snapshots failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "list_snapshots", vmID, dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	s.recordAudit(reqID, dec.Actor, provName, "list_snapshots", vmID, dec.PlanHash, nil, "succeeded", nil, "", dur)
	writeSuccess(w, http.StatusOK, reqID, map[string]any{"snapshots": snaps}, "", dur)
}

// handleCreateSnapshot اسنپ‌شات جدید می‌سازد (POST /v1/{provider}/vms/{id}/snapshots).
func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	var req provider.SnapshotRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		dur := time.Since(start).Milliseconds()
		perr := provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err)
		s.recordAudit(reqID, actorHeader(r), provName, "create_snapshot", vmID, "", nil, "denied", perr, "", dur)
		writeError(w, reqID, perr, nil, dur)
		return
	}

	params := map[string]any{"name": req.Name}
	if req.Description != "" {
		params["description"] = req.Description
	}
	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             "create_snapshot",
		Provider:       provName,
		TargetID:       vmID,
		Params:         params,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "create_snapshot", vmID, r.Header.Get("X-Plan-Hash"), params, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "create_snapshot", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.CreateSnapshot(ctx, vmID, req)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider create snapshot failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "snapshot", req.Name, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "create_snapshot", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, "create_snapshot", vmID, dec.PlanHash, params, st, nil, taskID, dur)
	writeOpResult(w, reqID, res, dur)
}

// handleSnapshotAction مسیر POST /v1/{provider}/vms/{id}/snapshots/{name}:revert را پردازش می‌کند.
func (s *Server) handleSnapshotAction(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")
	action := r.PathValue("action")

	if !strings.HasSuffix(action, ":revert") {
		dur := time.Since(start).Milliseconds()
		perr := provider.NewError(provider.ErrPolicyDenied, "unsupported snapshot action (expected {name}:revert)", false, nil)
		s.recordAudit(reqID, actorHeader(r), provName, "revert_snapshot", vmID, "", map[string]any{"action": action}, "denied", perr, "", dur)
		writeError(w, reqID, perr, nil, dur)
		return
	}
	snapName := strings.TrimSuffix(action, ":revert")
	params := map[string]any{"name": snapName}

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             "revert_snapshot",
		Provider:       provName,
		TargetID:       vmID,
		Params:         params,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "revert_snapshot", vmID, r.Header.Get("X-Plan-Hash"), params, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "revert_snapshot", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.RevertSnapshot(ctx, vmID, snapName)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider revert snapshot failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "snapshot", snapName, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "revert_snapshot", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, "revert_snapshot", vmID, dec.PlanHash, params, st, nil, taskID, dur)
	writeOpResult(w, reqID, res, dur)
}

// handleDeleteSnapshot یک اسنپ‌شات را حذف می‌کند (DELETE /v1/{provider}/vms/{id}/snapshots/{name}).
func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")
	snapName := r.PathValue("name")
	params := map[string]any{"name": snapName}

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             "delete_snapshot",
		Provider:       provName,
		TargetID:       vmID,
		Params:         params,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "delete_snapshot", vmID, r.Header.Get("X-Plan-Hash"), params, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "delete_snapshot", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.DeleteSnapshot(ctx, vmID, snapName)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider delete snapshot failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "snapshot", snapName, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "delete_snapshot", vmID, dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, "delete_snapshot", vmID, dec.PlanHash, params, st, nil, taskID, dur)
	writeOpResult(w, reqID, res, dur)
}

// handleCloneVM کلون از Template را با Timeout سیصد ثانیه، Policy و Quota اجرا می‌کند.
func (s *Server) handleCloneVM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")

	var req provider.CloneRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		dur := time.Since(start).Milliseconds()
		perr := provider.NewError(provider.ErrPolicyDenied, "invalid JSON request body", false, err)
		s.recordAudit(reqID, actorHeader(r), provName, "clone_vm", "", "", nil, "denied", perr, "", dur)
		writeError(w, reqID, perr, nil, dur)
		return
	}

	params := map[string]any{
		"template":  req.Template,
		"name":      req.Name,
		"resources": resourceSpecToMap(req.Resources),
		"start":     req.Start,
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "clone_vm", "", "", params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	var quotaCheck func() error
	if s.cfg != nil && s.cfg.LabPolicy.MaxVMsPerProvider > 0 {
		quotaCheck = func() error {
			qCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			vms, listErr := p.ListVMs(qCtx)
			if listErr != nil {
				return listErr
			}
			activeCount := 0
			for _, vm := range vms {
				if !vm.IsTemplate {
					activeCount++
				}
			}
			if activeCount >= s.cfg.LabPolicy.MaxVMsPerProvider {
				return provider.NewError(
					provider.ErrQuotaExceeded,
					"provider VM quota (max_vms_per_provider) reached",
					false,
					nil,
				)
			}
			return nil
		}
	}

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             "clone_vm",
		Provider:       provName,
		Params:         params,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
		CPU:            req.Resources.CPU,
		RAMMB:          req.Resources.RAMMB,
		CloneName:      req.Name,
		Template:       req.Template,
		QuotaCheck:     quotaCheck,
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "clone_vm", "", r.Header.Get("X-Plan-Hash"), params, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cloneTimeout())
	defer cancel()

	res, err := p.CloneVM(ctx, req)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider clone vm failed",
			"request_id", reqID, "provider", provName, "template", req.Template, "name", req.Name, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "clone_vm", "", dec.PlanHash, params, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, "clone_vm", res.VMID, dec.PlanHash, params, st, nil, taskID, dur)
	writeOpResultStatus(w, http.StatusCreated, reqID, res, dur)
}

// handleDeleteVM یک ماشین مجازی خاموش را حذف می‌کند (DELETE /v1/{provider}/vms/{id}).
func (s *Server) handleDeleteVM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := RequestIDFromContext(r.Context())
	provName := r.PathValue("provider")
	vmID := r.PathValue("id")

	dec, err := s.policy.Evaluate(policy.CheckRequest{
		Op:             "delete_vm",
		Provider:       provName,
		TargetID:       vmID,
		PlanHashHeader: r.Header.Get("X-Plan-Hash"),
		ApprovalToken:  r.Header.Get("X-Approval-Token"),
		ActorFallback:  actorHeader(r),
	})
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, actorHeader(r), provName, "delete_vm", vmID, r.Header.Get("X-Plan-Hash"), nil, "denied", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	p, err := s.registry.Get(provName)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		s.recordAudit(reqID, dec.Actor, provName, "delete_vm", vmID, dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.opTimeout())
	defer cancel()

	res, err := p.DeleteVM(ctx, vmID)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		s.logger.Warn("provider delete vm failed",
			"request_id", reqID, "provider", provName, "vm_id", vmID, "error", err,
		)
		s.recordAudit(reqID, dec.Actor, provName, "delete_vm", vmID, dec.PlanHash, nil, "failed", err, "", dur)
		writeError(w, reqID, err, nil, dur)
		return
	}

	st, taskID := opResultStatus(res)
	s.recordAudit(reqID, dec.Actor, provName, "delete_vm", vmID, dec.PlanHash, nil, st, nil, taskID, dur)
	writeOpResult(w, reqID, res, dur)
}

func resourceSpecToMap(spec provider.ResourceSpec) map[string]any {
	m := make(map[string]any)
	if spec.CPU != nil {
		m["cpu"] = *spec.CPU
	}
	if spec.RAMMB != nil {
		m["ram_mb"] = *spec.RAMMB
	}
	return m
}