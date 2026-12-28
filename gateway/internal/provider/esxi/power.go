package esxi

import (
	"context"
	"fmt"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"vm-assistant/gateway/internal/provider"
)

// Power عملیات start، shutdown، stop و reboot را با رعایت ایدمپوتنتی و بررسی VMware Tools اجرا می‌کند.
func (p *Provider) Power(ctx context.Context, id string, action provider.PowerAction) (*provider.OpResult, error) {
	startedAt := time.Now()

	nativeID, err := parseNativeID(id)
	if err != nil {
		return nil, err
	}

	client, err := p.ensureClient(ctx)
	if err != nil {
		return nil, err
	}

	ref := types.ManagedObjectReference{
		Type:  "VirtualMachine",
		Value: nativeID,
	}
	vmObj := object.NewVirtualMachine(client.Client, ref)

	// خواندن هم‌زمان summary (وضعیت توان و Template) و guest (وضعیت VMware Tools)
	var mvm mo.VirtualMachine
	if err := vmObj.Properties(ctx, ref, []string{"summary", "guest"}, &mvm); err != nil {
		return nil, mapError(err, fmt.Sprintf("vm %q not found", id))
	}

	if p.isTemplate(mvm.Summary.Config.Name, mvm.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot run power operations on a template", false, nil)
	}

	state := mapPowerState(mvm.Summary.Runtime.PowerState)
	toolsRunning := mvm.Guest.ToolsRunningStatus == string(types.VirtualMachineToolsRunningStatusGuestToolsRunning)

	switch action {
	case provider.ActionStart:
		if state == provider.PowerRunning {
			return &provider.OpResult{State: provider.OpSucceeded, Noop: true, DurationMS: time.Since(startedAt).Milliseconds()}, nil
		}
		task, err := vmObj.PowerOn(ctx)
		if err != nil {
			return nil, mapError(err, "esxi power start failed")
		}
		return waitTask(ctx, task, string(action), startedAt)

	case provider.ActionStop:
		if state == provider.PowerStopped {
			return &provider.OpResult{State: provider.OpSucceeded, Noop: true, DurationMS: time.Since(startedAt).Milliseconds()}, nil
		}
		task, err := vmObj.PowerOff(ctx)
		if err != nil {
			return nil, mapError(err, "esxi power stop failed")
		}
		return waitTask(ctx, task, string(action), startedAt)

	case provider.ActionShutdown:
		if state == provider.PowerStopped {
			return &provider.OpResult{State: provider.OpSucceeded, Noop: true, DurationMS: time.Since(startedAt).Milliseconds()}, nil
		}
		// قاعدهٔ یکسان‌سازی: نبود VMware Tools ← خطای INVALID_STATE (هرگز تبدیل خودکار به Stop نشود)
		if !toolsRunning {
			return nil, provider.NewError(
				provider.ErrInvalidState,
				"VMware Tools is not running; graceful shutdown requires guest tools (use stop for forced power off)",
				false,
				nil,
			)
		}
		if err := vmObj.ShutdownGuest(ctx); err != nil {
			return nil, mapError(err, "esxi guest shutdown failed")
		}
		return waitForPowerState(ctx, vmObj, types.VirtualMachinePowerStatePoweredOff, string(action), startedAt)

	case provider.ActionReboot:
		if state != provider.PowerRunning {
			return nil, provider.NewError(provider.ErrInvalidState, "cannot reboot a VM that is not running", false, nil)
		}
		if !toolsRunning {
			return nil, provider.NewError(
				provider.ErrInvalidState,
				"VMware Tools is not running; graceful reboot requires guest tools",
				false,
				nil,
			)
		}
		if err := vmObj.RebootGuest(ctx); err != nil {
			return nil, mapError(err, "esxi guest reboot failed")
		}
		return &provider.OpResult{State: provider.OpSucceeded, DurationMS: time.Since(startedAt).Milliseconds()}, nil

	default:
		return nil, provider.NewError(provider.ErrPolicyDenied, fmt.Sprintf("unsupported power action %q", action), false, nil)
	}
}
