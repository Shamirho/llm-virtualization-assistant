package policy

import (
	"regexp"
	"testing"
	"time"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
)

func testConfig() *config.Config {
	return &config.Config{
		Security: config.SecurityConfig{
			ServiceToken:       "svc-token",
			ApprovalHMACSecret: "test-hmac-secret-123",
		},
		Operations: config.OperationsSpec{
			Operations: map[string]config.OperationRule{
				"list_vms":        {RiskLevel: "L0", RequiresApproval: false, Enabled: true},
				"power_start":     {RiskLevel: "L1", RequiresApproval: true, Enabled: true},
				"power_reboot":    {RiskLevel: "L1", RequiresApproval: true, Enabled: false},
				"reconfigure_vm":  {RiskLevel: "L2", RequiresApproval: true, Enabled: true},
				"clone_vm":        {RiskLevel: "L2", RequiresApproval: true, Enabled: true},
				"delete_vm":       {RiskLevel: "L3", RequiresApproval: true, Enabled: true},
			},
		},
		LabPolicy: config.LabPolicySpec{
			MaxVCPU:           2,
			MaxRAMMB:          2048,
			MaxVMsPerProvider: 6,
			NamePattern:       "^[a-z0-9-]{3,32}$",
			NameRegex:         regexp.MustCompile("^[a-z0-9-]{3,32}$"),
			AllowedTemplates:  []string{"alpine-min", "tpl-alpine-esxi"},
			ProtectedVMs:      []string{"proxmox:105", "esxi:3"},
		},
	}
}

func TestEngine_PolicyAndApproval(t *testing.T) {
	cfg := testConfig()
	eng := NewEngine(cfg)
	now := time.Now()

	cpu1, cpu4, ram512, ram4096 := 1, 4, 512, 4096

	// ۱. عملیات L0 بدون توکن مجاز است
	if _, err := eng.Evaluate(CheckRequest{Op: "list_vms", Provider: "proxmox"}); err != nil {
		t.Fatalf("expected L0 list_vms to pass, got %v", err)
	}

	// ۲. عملیات غیرفعال (Plan B) باید با POLICY_DENIED رد شود
	if _, err := eng.Evaluate(CheckRequest{Op: "power_reboot", Provider: "proxmox", TargetID: "proxmox:200"}); !hasCode(err, provider.ErrPolicyDenied) {
		t.Fatalf("expected POLICY_DENIED for disabled op, got %v", err)
	}

	// ۳. VM محافظت‌شده باید با POLICY_DENIED رد شود (حتی با ID بدون پیشوند)
	for _, id := range []string{"proxmox:105", "105", "esxi:3"} {
		prov := "proxmox"
		if id == "esxi:3" {
			prov = "esxi"
		}
		if _, err := eng.Evaluate(CheckRequest{Op: "delete_vm", Provider: prov, TargetID: id}); !hasCode(err, provider.ErrPolicyDenied) {
			t.Fatalf("expected POLICY_DENIED for protected vm %q, got %v", id, err)
		}
	}

	// ۴. تجاوز از سقف CPU/RAM باید QUOTA_EXCEEDED بدهد
	if _, err := eng.Evaluate(CheckRequest{Op: "reconfigure_vm", Provider: "proxmox", TargetID: "proxmox:200", CPU: &cpu4}); !hasCode(err, provider.ErrQuotaExceeded) {
		t.Fatalf("expected QUOTA_EXCEEDED for cpu=4, got %v", err)
	}
	if _, err := eng.Evaluate(CheckRequest{Op: "reconfigure_vm", Provider: "proxmox", TargetID: "proxmox:200", RAMMB: &ram4096}); !hasCode(err, provider.ErrQuotaExceeded) {
		t.Fatalf("expected QUOTA_EXCEEDED for ram=4096, got %v", err)
	}

	// ۵. الگوی نام نامعتبر و Template غیرمجاز در Clone
	if _, err := eng.Evaluate(CheckRequest{Op: "clone_vm", Provider: "proxmox", CloneName: "BAD_NAME!", Template: "alpine-min", CPU: &cpu1, RAMMB: &ram512}); !hasCode(err, provider.ErrPolicyDenied) {
		t.Fatalf("expected POLICY_DENIED for invalid name, got %v", err)
	}
	if _, err := eng.Evaluate(CheckRequest{Op: "clone_vm", Provider: "proxmox", CloneName: "t-vm-01", Template: "unknown-tpl", CPU: &cpu1, RAMMB: &ram512}); !hasCode(err, provider.ErrPolicyDenied) {
		t.Fatalf("expected POLICY_DENIED for disallowed template, got %v", err)
	}

	// ۶. عملیات L1 بدون توکن باید APPROVAL_REQUIRED بدهد
	params := map[string]any{"action": "start"}
	if _, err := eng.Evaluate(CheckRequest{Op: "power_start", Provider: "proxmox", TargetID: "proxmox:200", Params: params}); !hasCode(err, provider.ErrApprovalRequired) {
		t.Fatalf("expected APPROVAL_REQUIRED without token, got %v", err)
	}

	// ۷. صدور توکن معتبر، اجرای موفق اول، و رد شدن Replay با همان Nonce
	planHash, err := PlanHash("power_start", "proxmox", "proxmox:200", params)
	if err != nil {
		t.Fatalf("PlanHash failed: %v", err)
	}
	tok, err := IssueToken(cfg.Security.ApprovalHMACSecret.Value(), TokenClaims{
		PlanHash: planHash,
		Op:       "power_start",
		Actor:    "amirho",
		Nonce:    "nonce-unique-1",
		Exp:      now.Add(5 * time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	dec, err := eng.Evaluate(CheckRequest{
		Op:             "power_start",
		Provider:       "proxmox",
		TargetID:       "proxmox:200",
		Params:         params,
		PlanHashHeader: planHash,
		ApprovalToken:  tok,
	})
	if err != nil {
		t.Fatalf("expected valid token to succeed, got %v", err)
	}
	if dec.Actor != "amirho" || dec.PlanHash != planHash {
		t.Fatalf("unexpected decision: %+v", dec)
	}

	// تکرار همان توکن (Replay) باید رد شود
	if _, err := eng.Evaluate(CheckRequest{
		Op:            "power_start",
		Provider:      "proxmox",
		TargetID:      "proxmox:200",
		Params:        params,
		ApprovalToken: tok,
	}); !hasCode(err, provider.ErrApprovalRequired) {
		t.Fatalf("expected APPROVAL_REQUIRED on nonce replay, got %v", err)
	}

	// ۸. توکن منقضی‌شده و توکن با بدنهٔ دست‌کاری‌شده
	expiredTok, _ := IssueToken(cfg.Security.ApprovalHMACSecret.Value(), TokenClaims{
		PlanHash: planHash,
		Op:       "power_start",
		Actor:    "amirho",
		Nonce:    "nonce-expired",
		Exp:      now.Add(-1 * time.Minute).Unix(),
	})
	if _, err := eng.Evaluate(CheckRequest{Op: "power_start", Provider: "proxmox", TargetID: "proxmox:200", Params: params, ApprovalToken: expiredTok}); !hasCode(err, provider.ErrApprovalRequired) {
		t.Fatalf("expected APPROVAL_REQUIRED for expired token, got %v", err)
	}

	tamperedTok, _ := IssueToken(cfg.Security.ApprovalHMACSecret.Value(), TokenClaims{
		PlanHash: planHash,
		Op:       "power_start",
		Actor:    "amirho",
		Nonce:    "nonce-tamper",
		Exp:      now.Add(5 * time.Minute).Unix(),
	})
	if _, err := eng.Evaluate(CheckRequest{
		Op:            "power_start",
		Provider:      "proxmox",
		TargetID:      "proxmox:999", // هدف دست‌کاری‌شده
		Params:        params,
		ApprovalToken: tamperedTok,
	}); !hasCode(err, provider.ErrApprovalRequired) {
		t.Fatalf("expected APPROVAL_REQUIRED for tampered target, got %v", err)
	}
}

func hasCode(err error, code provider.ErrorCode) bool {
	pe, ok := provider.AsProviderError(err)
	return ok && pe.Code == code
}