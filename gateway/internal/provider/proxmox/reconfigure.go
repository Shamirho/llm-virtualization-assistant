package proxmox

import (
	"context"
	"fmt"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/provider"
)

// Reconfigure تعداد vCPU و/یا RAM را فقط روی VM خاموش تغییر می‌دهد.
func (p *Provider) Reconfigure(ctx context.Context, id string, spec provider.ResourceSpec) (*provider.OpResult, error) {
	startedAt := time.Now()

	if spec.CPU == nil && spec.RAMMB == nil {
		return nil, provider.NewError(provider.ErrPolicyDenied, "at least one of cpu or ram_mb must be provided", false, nil)
	}
	if spec.CPU != nil && *spec.CPU <= 0 {
		return nil, provider.NewError(provider.ErrPolicyDenied, "cpu must be greater than 0", false, nil)
	}
	if spec.RAMMB != nil && *spec.RAMMB <= 0 {
		return nil, provider.NewError(provider.ErrPolicyDenied, "ram_mb must be greater than 0", false, nil)
	}

	vmid, err := parseVMID(id)
	if err != nil {
		return nil, err
	}

	vm, err := p.loadVM(ctx, vmid, id)
	if err != nil {
		return nil, err
	}
	if bool(vm.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot reconfigure a template", false, nil)
	}

	// قاعدهٔ یکسان‌سازی: تغییر منابع فقط روی VM خاموش مجاز است.
	if mapPowerState(vm.Status, vm.QMPStatus) != provider.PowerStopped {
		return nil, provider.NewError(
			provider.ErrInvalidState,
			"VM must be stopped before reconfiguring CPU or RAM",
			false,
			nil,
		)
	}

	currentRAMMB := int(vm.MaxMem / (1024 * 1024))
	cpuSame := spec.CPU == nil || *spec.CPU == vm.CPUs
	ramSame := spec.RAMMB == nil || *spec.RAMMB == currentRAMMB
	if cpuSame && ramSame {
		return &provider.OpResult{
			State:      provider.OpSucceeded,
			Noop:       true,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}, nil
	}

	payload := make(map[string]any)
	if spec.CPU != nil {
		payload["cores"] = *spec.CPU
	}
	if spec.RAMMB != nil {
		payload["memory"] = *spec.RAMMB
	}

	var upid goproxmox.UPID
	path := fmt.Sprintf("/nodes/%s/qemu/%d/config", p.cfg.Node, vmid)
	if err := p.client.Post(ctx, path, payload, &upid); err != nil {
		return nil, mapError(err, "failed to reconfigure proxmox vm")
	}

	if upid == "" {
		return &provider.OpResult{
			State:      provider.OpSucceeded,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}, nil
	}
	return waitTask(ctx, goproxmox.NewTask(upid, p.client), "reconfigure", startedAt)
}
