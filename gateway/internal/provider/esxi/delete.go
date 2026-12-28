package esxi

import (
	"context"
	"time"

	"vm-assistant/gateway/internal/provider"
)

// DeleteVM فقط ماشین مجازی خاموش (و غیر Template / غیر Golden VM) را از ESXi و Datastore حذف می‌کند.
func (p *Provider) DeleteVM(ctx context.Context, id string) (*provider.OpResult, error) {
	startedAt := time.Now()

	vmObj, mvm, err := p.loadVMProperties(ctx, id, []string{"summary"})
	if err != nil {
		return nil, err
	}

	if p.isTemplate(mvm.Summary.Config.Name, mvm.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot delete a template", false, nil)
	}

	if mapPowerState(mvm.Summary.Runtime.PowerState) != provider.PowerStopped {
		return nil, provider.NewError(provider.ErrInvalidState, "VM must be stopped before deletion", false, nil)
	}

	task, err := vmObj.Destroy(ctx)
	if err != nil {
		return nil, mapError(err, "failed to delete esxi vm")
	}
	return waitTask(ctx, task, "delete_vm", startedAt)
}
