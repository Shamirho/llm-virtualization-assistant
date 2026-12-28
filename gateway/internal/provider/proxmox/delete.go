package proxmox

import (
	"context"
	"fmt"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/provider"
)

// DeleteVM فقط ماشین مجازی خاموش (و غیر Template) را به همراه دیسک‌هایش حذف می‌کند.
func (p *Provider) DeleteVM(ctx context.Context, id string) (*provider.OpResult, error) {
	startedAt := time.Now()

	vmid, err := parseVMID(id)
	if err != nil {
		return nil, err
	}

	vm, err := p.loadVM(ctx, vmid, id)
	if err != nil {
		return nil, err
	}

	if bool(vm.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot delete a template", false, nil)
	}

	if mapPowerState(vm.Status, vm.QMPStatus) != provider.PowerStopped {
		return nil, provider.NewError(provider.ErrInvalidState, "VM must be stopped before deletion", false, nil)
	}

	var upid goproxmox.UPID
	path := fmt.Sprintf("/nodes/%s/qemu/%d?destroy-unreferenced-disks=1&purge=1", p.cfg.Node, vmid)
	if err := p.client.Delete(ctx, path, &upid); err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to delete proxmox vm %q", id))
	}

	return waitTask(ctx, goproxmox.NewTask(upid, p.client), "delete_vm", startedAt)
}
