package proxmox

import (
	"context"
	"fmt"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/provider"
)

// Power عملیات start، shutdown، stop و reboot را با رعایت ایدمپوتنتی روی Proxmox اجرا می‌کند.
func (p *Provider) Power(ctx context.Context, id string, action provider.PowerAction) (*provider.OpResult, error) {
	startedAt := time.Now()

	vmid, err := parseVMID(id)
	if err != nil {
		return nil, err
	}

	node, err := p.client.Node(ctx, p.cfg.Node)
	if err != nil {
		return nil, mapError(err, "failed to load proxmox node")
	}

	vm, err := node.VirtualMachine(ctx, vmid)
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("vm %q not found", id))
	}

	if bool(vm.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot run power operations on a template", false, nil)
	}

	state := mapPowerState(vm.Status, vm.QMPStatus)

	// بررسی ایدمپوتنت بودن و پیش‌شرط وضعیت VM پیش از ارسال دستور به هایپروایزر
	switch action {
	case provider.ActionStart:
		if state == provider.PowerRunning {
			return &provider.OpResult{State: provider.OpSucceeded, Noop: true, DurationMS: time.Since(startedAt).Milliseconds()}, nil
		}
	case provider.ActionStop, provider.ActionShutdown:
		if state == provider.PowerStopped {
			return &provider.OpResult{State: provider.OpSucceeded, Noop: true, DurationMS: time.Since(startedAt).Milliseconds()}, nil
		}
	case provider.ActionReboot:
		if state != provider.PowerRunning {
			return nil, provider.NewError(provider.ErrInvalidState, "cannot reboot a VM that is not running", false, nil)
		}
	default:
		return nil, provider.NewError(provider.ErrPolicyDenied, fmt.Sprintf("unsupported power action %q", action), false, nil)
	}

	var task *goproxmox.Task
	switch action {
	case provider.ActionStart:
		task, err = vm.Start(ctx)
	case provider.ActionShutdown:
		task, err = vm.Shutdown(ctx)
	case provider.ActionStop:
		task, err = vm.Stop(ctx)
	case provider.ActionReboot:
		task, err = vm.Reboot(ctx)
	}
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("proxmox power %s failed", action))
	}

	return waitTask(ctx, task, string(action), startedAt)
}
