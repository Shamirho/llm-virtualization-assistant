package policy

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
)

// CheckRequest اطلاعات لازم برای ارزیابی یک درخواست در موتور Policy است.
type CheckRequest struct {
	Op             string
	Provider       string
	TargetID       string
	Params         map[string]any
	PlanHashHeader string
	ApprovalToken  string
	ActorFallback  string

	CPU       *int
	RAMMB     *int
	CloneName string
	Template  string

	// QuotaCheck (اختیاری) پس از تأیید امضای توکن و پیش از مصرف Nonce اجرا می‌شود
	// تا درخواست نامعتبر هیچ فراخوانی به هایپروایزر نزند.
	QuotaCheck func() error
}

// Decision نتیجهٔ موفق ارزیابی Policy و HITL است.
type Decision struct {
	PlanHash string
	Actor    string
}

// Engine قوانین operations.yaml، lab_policy.yaml و مصرف یک‌بارمصرف Nonce را اعمال می‌کند.
type Engine struct {
	cfg              *config.Config
	protectedVMs     map[string]struct{}
	allowedTemplates map[string]struct{}

	mu         sync.Mutex
	usedNonces map[string]int64
	nowFn      func() time.Time
}

func NewEngine(cfg *config.Config) *Engine {
	protected := make(map[string]struct{})
	templates := make(map[string]struct{})
	if cfg != nil {
		for _, v := range cfg.LabPolicy.ProtectedVMs {
			if s := strings.ToLower(strings.TrimSpace(v)); s != "" {
				protected[s] = struct{}{}
			}
		}
		for _, t := range cfg.LabPolicy.AllowedTemplates {
			if s := strings.ToLower(strings.TrimSpace(t)); s != "" {
				templates[s] = struct{}{}
			}
		}
	}
	return &Engine{
		cfg:              cfg,
		protectedVMs:     protected,
		allowedTemplates: templates,
		usedNonces:       make(map[string]int64),
		nowFn:            time.Now,
	}
}

// Evaluate تمام لایه‌های Allow-list، سیاست آزمایشگاه، امضای HMAC، انقضا و Nonce را بررسی می‌کند.
func (e *Engine) Evaluate(req CheckRequest) (*Decision, error) {
	if e.cfg == nil {
		return nil, provider.NewError(provider.ErrInternal, "policy engine is not configured", false, nil)
	}

	// ۱. بررسی Allow-list و فعال بودن عملیات در operations.yaml
	rule, exists := e.cfg.Operations.Operations[req.Op]
	if !exists || !rule.Enabled {
		return nil, provider.NewError(
			provider.ErrPolicyDenied,
			fmt.Sprintf("operation %q is disabled or not in allow-list", req.Op),
			false,
			nil,
		)
	}

	// ۲. محافظت از VMهای حساس در عملیات تغییری (L1..L3)
	if rule.RiskLevel != "L0" && strings.TrimSpace(req.TargetID) != "" {
		if e.isProtected(req.Provider, req.TargetID) {
			return nil, provider.NewError(
				provider.ErrPolicyDenied,
				fmt.Sprintf("target vm %q is protected by lab policy", req.TargetID),
				false,
				nil,
			)
		}
	}

	// ۳. کنترل سقف منابع سخت‌افزاری (CPU / RAM)
	if req.CPU != nil {
		if *req.CPU < 1 {
			return nil, provider.NewError(provider.ErrPolicyDenied, "cpu must be at least 1", false, nil)
		}
		if e.cfg.LabPolicy.MaxVCPU > 0 && *req.CPU > e.cfg.LabPolicy.MaxVCPU {
			return nil, provider.NewError(
				provider.ErrQuotaExceeded,
				fmt.Sprintf("requested cpu (%d) exceeds lab_policy max_vcpu (%d)", *req.CPU, e.cfg.LabPolicy.MaxVCPU),
				false,
				nil,
			)
		}
	}
	if req.RAMMB != nil {
		if *req.RAMMB < 64 {
			return nil, provider.NewError(provider.ErrPolicyDenied, "ram_mb must be at least 64", false, nil)
		}
		if e.cfg.LabPolicy.MaxRAMMB > 0 && *req.RAMMB > e.cfg.LabPolicy.MaxRAMMB {
			return nil, provider.NewError(
				provider.ErrQuotaExceeded,
				fmt.Sprintf("requested ram_mb (%d) exceeds lab_policy max_ram_mb (%d)", *req.RAMMB, e.cfg.LabPolicy.MaxRAMMB),
				false,
				nil,
			)
		}
	}

	// ۴. قوانین اختصاصی Clone: الگوی نام مجاز و فهرست Templateهای مجاز
	if req.Op == "clone_vm" {
		name := strings.TrimSpace(req.CloneName)
		if name == "" {
			return nil, provider.NewError(provider.ErrPolicyDenied, "vm name is required", false, nil)
		}
		if e.cfg.LabPolicy.NameRegex != nil && !e.cfg.LabPolicy.NameRegex.MatchString(name) {
			return nil, provider.NewError(
				provider.ErrPolicyDenied,
				fmt.Sprintf("vm name %q does not match allowed pattern %q", name, e.cfg.LabPolicy.NamePattern),
				false,
				nil,
			)
		}

		tpl := strings.TrimSpace(req.Template)
		if tpl == "" {
			return nil, provider.NewError(provider.ErrPolicyDenied, "template is required", false, nil)
		}
		if len(e.allowedTemplates) > 0 {
			if _, ok := e.allowedTemplates[strings.ToLower(tpl)]; !ok {
				return nil, provider.NewError(
					provider.ErrPolicyDenied,
					fmt.Sprintf("template %q is not in allowed_templates", tpl),
					false,
					nil,
				)
			}
		}
	}

	// ۵. محاسبهٔ مستقل plan_hash از بدنهٔ درخواست
	planHash, err := PlanHash(req.Op, req.Provider, req.TargetID, req.Params)
	if err != nil {
		return nil, provider.NewError(provider.ErrInternal, "failed to compute plan hash", false, err)
	}

	actor := strings.TrimSpace(req.ActorFallback)
	if actor == "" {
		actor = "service"
	}

	// ۶. اعتبارسنجی توکن تأیید انسانی (HITL) برای عملیات L1 تا L3
	var verifiedClaims *TokenClaims
	if rule.RequiresApproval {
		if hdrHash := strings.TrimSpace(req.PlanHashHeader); hdrHash != "" && !strings.EqualFold(hdrHash, planHash) {
			return nil, provider.NewError(
				provider.ErrApprovalRequired,
				"X-Plan-Hash header does not match request payload",
				false,
				nil,
			)
		}

		if strings.TrimSpace(req.ApprovalToken) == "" {
			return nil, provider.NewError(
				provider.ErrApprovalRequired,
				fmt.Sprintf("approval token (X-Approval-Token) is required for %q (%s)", req.Op, rule.RiskLevel),
				false,
				nil,
			)
		}

		claims, err := VerifyToken(e.cfg.Security.ApprovalHMACSecret.Value(), req.ApprovalToken, e.nowFn())
		if err != nil {
			return nil, provider.NewError(provider.ErrApprovalRequired, err.Error(), false, err)
		}
		if claims.Op != req.Op {
			return nil, provider.NewError(
				provider.ErrApprovalRequired,
				fmt.Sprintf("approval token op %q does not match requested op %q", claims.Op, req.Op),
				false,
				nil,
			)
		}
		if !strings.EqualFold(claims.PlanHash, planHash) {
			return nil, provider.NewError(
				provider.ErrApprovalRequired,
				"approval token plan_hash does not match request payload",
				false,
				nil,
			)
		}
		if e.isNonceUsed(claims.Nonce) {
			return nil, provider.NewError(
				provider.ErrApprovalRequired,
				"approval token nonce has already been used (replay rejected)",
				false,
				nil,
			)
		}
		verifiedClaims = claims
		if strings.TrimSpace(claims.Actor) != "" {
			actor = claims.Actor
		}
	}

	// ۷. بررسی سهمیهٔ پویا (مثل max_vms_per_provider در Clone) پیش از مصرف نهایی Nonce
	if req.QuotaCheck != nil {
		if err := req.QuotaCheck(); err != nil {
			return nil, err
		}
	}

	// ۸. ثبت اتمیک Nonce به‌عنوان مصرف‌شده (جلوگیری از Race و Replay)
	if verifiedClaims != nil {
		if err := e.consumeNonce(verifiedClaims.Nonce, verifiedClaims.Exp); err != nil {
			return nil, err
		}
	}

	return &Decision{
		PlanHash: planHash,
		Actor:    actor,
	}, nil
}

func (e *Engine) isProtected(prov, targetID string) bool {
	lower := strings.ToLower(strings.TrimSpace(targetID))
	if _, ok := e.protectedVMs[lower]; ok {
		return true
	}
	if !strings.Contains(lower, ":") && prov != "" {
		if _, ok := e.protectedVMs[strings.ToLower(prov)+":"+lower]; ok {
			return true
		}
	}
	return false
}

func (e *Engine) isNonceUsed(nonce string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneExpiredLocked(e.nowFn().Unix())
	_, used := e.usedNonces[nonce]
	return used
}

func (e *Engine) consumeNonce(nonce string, exp int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneExpiredLocked(e.nowFn().Unix())
	if _, used := e.usedNonces[nonce]; used {
		return provider.NewError(
			provider.ErrApprovalRequired,
			"approval token nonce has already been used (replay rejected)",
			false,
			nil,
		)
	}
	e.usedNonces[nonce] = exp
	return nil
}

func (e *Engine) pruneExpiredLocked(nowUnix int64) {
	for n, exp := range e.usedNonces {
		if nowUnix > exp {
			delete(e.usedNonces, n)
		}
	}
}