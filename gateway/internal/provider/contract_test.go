package provider_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
	"vm-assistant/gateway/internal/provider/esxi"
	"vm-assistant/gateway/internal/provider/proxmox"
)

type contractConfig struct {
	template              string
	missingVMID           string
	missingTemplate       string
	testNamePrefix        string
	allowShutdownFallback bool // فقط برای vcsim اگر شبیه‌ساز VMware Tools را running برنگرداند
}

func TestContract_Proxmox(t *testing.T) {
	requireContractEnabled(t, "proxmox")

	url := envAny("", "PVE_URL", "PVE_HOST")
	if url == "" {
		t.Skip("PVE_URL/PVE_HOST is not set")
	}

	p, err := proxmox.New(config.ProxmoxConfig{
		URL:         strings.TrimRight(url, "/"),
		TokenID:     os.Getenv("PVE_TOKEN_ID"),
		TokenSecret: config.Secret(os.Getenv("PVE_TOKEN_SECRET")),
		Node:        envOr("PVE_NODE", "pve"),
		Pool:        os.Getenv("PVE_POOL"),
		Insecure:    resolvePVEInsecure(),
	})
	if err != nil {
		t.Fatalf("failed to init proxmox provider: %v", err)
	}

	runProviderContractSuite(t, p, contractConfig{
		template:        envOr("CONTRACT_PVE_TEMPLATE", "alpine-min"),
		missingVMID:     "proxmox:99999",
		missingTemplate: "tpl-does-not-exist",
		testNamePrefix:  "t-ct-pve",
	})
}

func TestContract_ESXi(t *testing.T) {
	requireContractEnabled(t, "esxi")

	url := envAny("", "ESXI_URL", "GOVC_URL")
	if url == "" {
		t.Skip("ESXI_URL/GOVC_URL is not set")
	}

	tpl := envOr("CONTRACT_ESXI_TEMPLATE", "tpl-alpine-esxi")
	p, err := esxi.New(config.ESXiConfig{
		URL:      url,
		User:     envAny("", "ESXI_USER", "GOVC_USERNAME"),
		Password: config.Secret(envAny("", "ESXI_PASSWORD", "GOVC_PASSWORD")),
		Insecure: envBool(envAny("true", "ESXI_INSECURE", "GOVC_INSECURE"), true),
	}, []string{tpl, "alpine-esxi", "tpl-alpine-esxi"})
	if err != nil {
		t.Fatalf("failed to init esxi provider: %v", err)
	}
	defer p.Close(context.Background())

	runProviderContractSuite(t, p, contractConfig{
		template:        tpl,
		missingVMID:     "esxi:99999",
		missingTemplate: "tpl-does-not-exist",
		testNamePrefix:  "t-ct-esxi",
	})
}

func TestContract_VCSIM(t *testing.T) {
	requireContractEnabled(t, "vcsim")

	url := strings.TrimSpace(os.Getenv("VCSIM_URL"))
	if url == "" {
		t.Skip("VCSIM_URL is not set (start vcsim -esx and export VCSIM_URL)")
	}

	tpl := envOr("CONTRACT_VCSIM_TEMPLATE", "DC0_H0_VM0")
	p, err := esxi.New(config.ESXiConfig{
		URL:      url,
		User:     envOr("VCSIM_USER", "user"),
		Password: config.Secret(envOr("VCSIM_PASSWORD", "pass")),
		Insecure: true,
	}, []string{tpl})
	if err != nil {
		t.Fatalf("failed to init vcsim esxi provider: %v", err)
	}
	defer p.Close(context.Background())

	runProviderContractSuite(t, p, contractConfig{
		template:              tpl,
		missingVMID:           "esxi:vm-99999",
		missingTemplate:       "tpl-does-not-exist",
		testNamePrefix:        "t-ct-vcsim",
		allowShutdownFallback: true,
	})
}

func runProviderContractSuite(t *testing.T, p provider.Provider, cfg contractConfig) {
	t.Helper()

	opCtx := func(d time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), d)
	}

	// 1. Health
	ctx, cancel := opCtx(15 * time.Second)
	if err := p.Health(ctx); err != nil {
		cancel()
		t.Fatalf("[%s] Health failed: %v", p.Name(), err)
	}
	cancel()

	// 2. ListVMs و اطمینان از شناسایی Template مبدا
	ctx, cancel = opCtx(30 * time.Second)
	vms, err := p.ListVMs(ctx)
	cancel()
	if err != nil {
		t.Fatalf("[%s] ListVMs failed: %v", p.Name(), err)
	}
	var tplVM *provider.VM
	for i := range vms {
		if strings.EqualFold(vms[i].Name, cfg.template) || vms[i].ID == cfg.template {
			tplVM = &vms[i]
			break
		}
	}
	if tplVM == nil {
		t.Fatalf("[%s] source template %q not found in ListVMs (%d VMs returned)", p.Name(), cfg.template, len(vms))
	}
	if !tplVM.IsTemplate {
		t.Fatalf("[%s] expected source %q to have is_template=true", p.Name(), cfg.template)
	}

	// 3. GetVM روی شناسهٔ ناموجود -> VM_NOT_FOUND
	ctx, cancel = opCtx(30 * time.Second)
	_, err = p.GetVM(ctx, cfg.missingVMID)
	cancel()
	requireErrorCode(t, err, provider.ErrVMNotFound, p.Name()+" GetVM missing")

	// 4. DeleteVM روی Template -> INVALID_STATE
	ctx, cancel = opCtx(30 * time.Second)
	_, err = p.DeleteVM(ctx, tplVM.ID)
	cancel()
	requireErrorCode(t, err, provider.ErrInvalidState, p.Name()+" DeleteVM template")

	// 5. CloneVM از Template ناموجود -> TEMPLATE_NOT_FOUND
	cloneName := fmt.Sprintf("%s-%d", cfg.testNamePrefix, time.Now().Unix()%100000)
	ctx, cancel = opCtx(60 * time.Second)
	_, err = p.CloneVM(ctx, provider.CloneRequest{
		Template:  cfg.missingTemplate,
		Name:      cloneName,
		Resources: provider.ResourceSpec{CPU: intPtr(1), RAMMB: intPtr(512)},
		Start:     false,
	})
	cancel()
	requireErrorCode(t, err, provider.ErrTemplateNotFound, p.Name()+" CloneVM missing template")

	// 6. CloneVM واقعی (خاموش، 1 vCPU، 512 MB)
	ctx, cancel = opCtx(300 * time.Second)
	cloneRes, err := p.CloneVM(ctx, provider.CloneRequest{
		Template:  cfg.template,
		Name:      cloneName,
		Resources: provider.ResourceSpec{CPU: intPtr(1), RAMMB: intPtr(512)},
		Start:     false,
	})
	cancel()
	if err != nil {
		t.Fatalf("[%s] CloneVM failed: %v", p.Name(), err)
	}
	if cloneRes.State != provider.OpSucceeded || cloneRes.VMID == "" {
		t.Fatalf("[%s] unexpected CloneVM result: %+v", p.Name(), cloneRes)
	}
	vmID := cloneRes.VMID
	t.Logf("[%s] cloned VM %s (%s) in %dms", p.Name(), vmID, cloneName, cloneRes.DurationMS)

	deleted := false
	t.Cleanup(func() {
		if deleted {
			return
		}
		cCtx, cCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cCancel()
		if vm, getErr := p.GetVM(cCtx, vmID); getErr == nil && vm.PowerState != provider.PowerStopped {
			_, _ = p.Power(cCtx, vmID, provider.ActionStop)
		}
		if _, delErr := p.DeleteVM(cCtx, vmID); delErr != nil {
			t.Logf("[%s] cleanup DeleteVM(%s) failed: %v", p.Name(), vmID, delErr)
		}
	})

	// 7. GetVM روی VM جدید و بررسی مشخصات یکسان
	ctx, cancel = opCtx(30 * time.Second)
	vm, err := p.GetVM(ctx, vmID)
	cancel()
	if err != nil {
		t.Fatalf("[%s] GetVM(%s) failed: %v", p.Name(), vmID, err)
	}
	if vm.Name != cloneName || vm.Provider != p.Name() || vm.PowerState != provider.PowerStopped ||
		vm.CPU != 1 || vm.RAMMB != 512 || vm.IsTemplate {
		t.Fatalf("[%s] unexpected cloned VM state: %+v", p.Name(), vm)
	}

	// 8. CloneVM با نام تکراری -> NAME_CONFLICT
	ctx, cancel = opCtx(60 * time.Second)
	_, err = p.CloneVM(ctx, provider.CloneRequest{
		Template:  cfg.template,
		Name:      cloneName,
		Resources: provider.ResourceSpec{CPU: intPtr(1), RAMMB: intPtr(512)},
		Start:     false,
	})
	cancel()
	requireErrorCode(t, err, provider.ErrNameConflict, p.Name()+" CloneVM duplicate name")

	// 9. Reconfigure روی VM خاموش (CPU=2، RAM=512) + تست noop
	ctx, cancel = opCtx(120 * time.Second)
	_, err = p.Reconfigure(ctx, vmID, provider.ResourceSpec{CPU: intPtr(2), RAMMB: intPtr(512)})
	cancel()
	if err != nil {
		t.Fatalf("[%s] Reconfigure failed: %v", p.Name(), err)
	}
	ctx, cancel = opCtx(60 * time.Second)
	noopCfg, err := p.Reconfigure(ctx, vmID, provider.ResourceSpec{CPU: intPtr(2), RAMMB: intPtr(512)})
	cancel()
	if err != nil || !noopCfg.Noop {
		t.Fatalf("[%s] expected Reconfigure noop=true, got res=%+v err=%v", p.Name(), noopCfg, err)
	}
	ctx, cancel = opCtx(30 * time.Second)
	vm, err = p.GetVM(ctx, vmID)
	cancel()
	if err != nil || vm.CPU != 2 || vm.RAMMB != 512 {
		t.Fatalf("[%s] Reconfigure not reflected in GetVM: vm=%+v err=%v", p.Name(), vm, err)
	}

	// 10. Start + تست ایدمپوتنتی noop=true
	ctx, cancel = opCtx(120 * time.Second)
	_, err = p.Power(ctx, vmID, provider.ActionStart)
	cancel()
	if err != nil {
		t.Fatalf("[%s] Power(start) failed: %v", p.Name(), err)
	}
	ctx, cancel = opCtx(30 * time.Second)
	noopStart, err := p.Power(ctx, vmID, provider.ActionStart)
	cancel()
	if err != nil || !noopStart.Noop {
		t.Fatalf("[%s] expected start noop=true, got res=%+v err=%v", p.Name(), noopStart, err)
	}

	// 11. Reconfigure روی VM روشن -> INVALID_STATE
	ctx, cancel = opCtx(30 * time.Second)
	_, err = p.Reconfigure(ctx, vmID, provider.ResourceSpec{CPU: intPtr(1)})
	cancel()
	requireErrorCode(t, err, provider.ErrInvalidState, p.Name()+" Reconfigure while running")

	// 12. DeleteVM روی VM روشن -> INVALID_STATE
	ctx, cancel = opCtx(30 * time.Second)
	_, err = p.DeleteVM(ctx, vmID)
	cancel()
	requireErrorCode(t, err, provider.ErrInvalidState, p.Name()+" DeleteVM while running")

	// 13. Shutdown نرم (با فرصت کوتاه برای بالا آمدن Guest Tools در Alpine)
	shutdownErr := waitAndShutdown(p, vmID, 2*time.Minute)
	if shutdownErr != nil {
		if cfg.allowShutdownFallback && hasErrorCode(shutdownErr, provider.ErrInvalidState) {
			t.Logf("[%s] shutdown returned INVALID_STATE on simulator (%v); falling back to stop", p.Name(), shutdownErr)
			ctx, cancel = opCtx(120 * time.Second)
			_, err = p.Power(ctx, vmID, provider.ActionStop)
			cancel()
			if err != nil {
				t.Fatalf("[%s] Power(stop) fallback failed: %v", p.Name(), err)
			}
		} else {
			t.Fatalf("[%s] Power(shutdown) failed: %v", p.Name(), shutdownErr)
		}
	}

	// تست ایدمپوتنتی stop روی VM خاموش -> noop=true
	ctx, cancel = opCtx(30 * time.Second)
	noopStop, err := p.Power(ctx, vmID, provider.ActionStop)
	cancel()
	if err != nil || !noopStop.Noop {
		t.Fatalf("[%s] expected stop noop=true, got res=%+v err=%v", p.Name(), noopStop, err)
	}

	// 14. چرخهٔ کامل Snapshot: Create -> Duplicate(NAME_CONFLICT) -> List -> Revert -> Delete -> Verify
	const snapName = "snap_contract1"
	ctx, cancel = opCtx(120 * time.Second)
	_, err = p.CreateSnapshot(ctx, vmID, provider.SnapshotRequest{Name: snapName, Description: "contract suite"})
	cancel()
	if err != nil {
		t.Fatalf("[%s] CreateSnapshot failed: %v", p.Name(), err)
	}

	ctx, cancel = opCtx(30 * time.Second)
	_, err = p.CreateSnapshot(ctx, vmID, provider.SnapshotRequest{Name: snapName})
	cancel()
	requireErrorCode(t, err, provider.ErrNameConflict, p.Name()+" CreateSnapshot duplicate")

	ctx, cancel = opCtx(30 * time.Second)
	snaps, err := p.ListSnapshots(ctx, vmID)
	cancel()
	if err != nil {
		t.Fatalf("[%s] ListSnapshots failed: %v", p.Name(), err)
	}
	foundSnap := false
	for _, s := range snaps {
		if s.Name == snapName && s.IsCurrent {
			foundSnap = true
			break
		}
	}
	if !foundSnap {
		t.Fatalf("[%s] snapshot %q with is_current=true not found in %+v", p.Name(), snapName, snaps)
	}

	ctx, cancel = opCtx(120 * time.Second)
	_, err = p.RevertSnapshot(ctx, vmID, snapName)
	cancel()
	if err != nil {
		t.Fatalf("[%s] RevertSnapshot failed: %v", p.Name(), err)
	}

	ctx, cancel = opCtx(120 * time.Second)
	_, err = p.DeleteSnapshot(ctx, vmID, snapName)
	cancel()
	if err != nil {
		t.Fatalf("[%s] DeleteSnapshot failed: %v", p.Name(), err)
	}

	// 15. DeleteVM نهایی و تأیید عدم وجود با VM_NOT_FOUND
	ctx, cancel = opCtx(120 * time.Second)
	_, err = p.DeleteVM(ctx, vmID)
	cancel()
	if err != nil {
		t.Fatalf("[%s] DeleteVM failed: %v", p.Name(), err)
	}
	deleted = true

	ctx, cancel = opCtx(30 * time.Second)
	_, err = p.GetVM(ctx, vmID)
	cancel()
	requireErrorCode(t, err, provider.ErrVMNotFound, p.Name()+" GetVM after delete")
}

func waitAndShutdown(p provider.Provider, vmID string, maxWait time.Duration) error {
	// فرصت کوتاه برای تکمیل بوت سیستم‌عامل مهمان و بالا آمدن Guest Tools
	time.Sleep(15 * time.Second)

	deadline := time.Now().Add(maxWait)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		_, err := p.Power(ctx, vmID, provider.ActionShutdown)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if !hasErrorCode(err, provider.ErrInvalidState) || time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(5 * time.Second)
	}
}

func requireContractEnabled(t *testing.T, backend string) {
	t.Helper()
	if os.Getenv("CONTRACT_TESTS") != "1" {
		t.Skip("skipping live contract test (set CONTRACT_TESTS=1 to run)")
	}
	target := strings.ToLower(strings.TrimSpace(os.Getenv("CONTRACT_BACKEND")))
	if target != "" && target != "all" && target != backend {
		t.Skipf("skipping %s contract test (CONTRACT_BACKEND=%s)", backend, target)
	}
}

func requireErrorCode(t *testing.T, err error, want provider.ErrorCode, desc string) {
	t.Helper()
	if !hasErrorCode(err, want) {
		t.Fatalf("%s: expected error code %s, got %v", desc, want, err)
	}
}

func hasErrorCode(err error, want provider.ErrorCode) bool {
	pe, ok := provider.AsProviderError(err)
	return ok && pe.Code == want
}

func intPtr(v int) *int { return &v }

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envAny(fallback string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return fallback
}

func envBool(raw string, fallback bool) bool {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return parsed
}

func resolvePVEInsecure() bool {
	if raw := strings.TrimSpace(os.Getenv("PVE_INSECURE")); raw != "" {
		return envBool(raw, true)
	}
	if raw := strings.TrimSpace(os.Getenv("PVE_VERIFY_SSL")); raw != "" {
		return !envBool(raw, false)
	}
	return true
}