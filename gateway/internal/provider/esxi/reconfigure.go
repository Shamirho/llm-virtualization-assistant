package esxi

import (
	"context"
	"time"

	"github.com/vmware/govmomi/vim25/types"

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

	vmObj, mvm, err := p.loadVMProperties(ctx, id, []string{"summary"})
	if err != nil {
		return nil, err
	}
	if p.isTemplate(mvm.Summary.Config.Name, mvm.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot reconfigure a template", false, nil)
	}

	// قاعدهٔ یکسان‌سازی: تغییر منابع فقط روی VM خاموش مجاز است.
	if mapPowerState(mvm.Summary.Runtime.PowerState) != provider.PowerStopped {
		return nil, provider.NewError(
			provider.ErrInvalidState,
			"VM must be stopped before reconfiguring CPU or RAM",
			false,
			nil,
		)
	}

	currentCPU := int(mvm.Summary.Config.NumCpu)
	currentRAMMB := int(mvm.Summary.Config.MemorySizeMB)
	cpuSame := spec.CPU == nil || *spec.CPU == currentCPU
	ramSame := spec.RAMMB == nil || *spec.RAMMB == currentRAMMB
	if cpuSame && ramSame {
		return &provider.OpResult{
			State:      provider.OpSucceeded,
			Noop:       true,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}, nil
	}

	configSpec := types.VirtualMachineConfigSpec{}
	if spec.CPU != nil {
		configSpec.NumCPUs = int32(*spec.CPU)
	}
	if spec.RAMMB != nil {
		configSpec.MemoryMB = int64(*spec.RAMMB)
	}

	task, err := vmObj.Reconfigure(ctx, configSpec)
	if err != nil {
		return nil, mapError(err, "failed to reconfigure esxi vm")
	}
	return waitTask(ctx, task, "reconfigure", startedAt)
}
