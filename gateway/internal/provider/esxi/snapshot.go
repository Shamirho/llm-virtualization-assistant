package esxi

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"vm-assistant/gateway/internal/provider"
)

// ListSnapshots درخت اسنپ‌شات‌های ESXi را پیمایش کرده و به لیست مسطح استاندارد تبدیل می‌کند.
func (p *Provider) ListSnapshots(ctx context.Context, id string) ([]provider.Snapshot, error) {
	_, mvm, err := p.loadVMProperties(ctx, id, []string{"summary", "snapshot"})
	if err != nil {
		return nil, err
	}

	if mvm.Snapshot == nil {
		return []provider.Snapshot{}, nil
	}

	var currentVal string
	if mvm.Snapshot.CurrentSnapshot != nil {
		currentVal = mvm.Snapshot.CurrentSnapshot.Value
	}

	out := make([]provider.Snapshot, 0)
	flattenSnapshotTree(mvm.Snapshot.RootSnapshotList, currentVal, &out)
	return out, nil
}

// CreateSnapshot اسنپ‌شات جدید همیشه بدون حافظه (memory=false, quiesce=false) می‌سازد.
func (p *Provider) CreateSnapshot(ctx context.Context, id string, req provider.SnapshotRequest) (*provider.OpResult, error) {
	startedAt := time.Now()
	snapName := strings.TrimSpace(req.Name)
	if snapName == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "snapshot name is required", false, nil)
	}

	vmObj, mvm, err := p.loadVMProperties(ctx, id, []string{"summary", "snapshot"})
	if err != nil {
		return nil, err
	}
	if p.isTemplate(mvm.Summary.Config.Name, mvm.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot create snapshot on a template", false, nil)
	}

	// جلوگیری از ساخت دو اسنپ‌شات هم‌نام (در ESXi به‌صورت پیش‌فرض نام تکراری مجاز است، ولی برای یکسانی با Proxmox رد می‌کنیم)
	if mvm.Snapshot != nil && snapshotNameExists(mvm.Snapshot.RootSnapshotList, snapName) {
		return nil, provider.NewError(provider.ErrNameConflict, fmt.Sprintf("snapshot %q already exists", snapName), false, nil)
	}

	task, err := vmObj.CreateSnapshot(ctx, snapName, req.Description, false, false)
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to create snapshot %q", snapName))
	}
	return waitTask(ctx, task, "create_snapshot", startedAt)
}

// RevertSnapshot ماشین مجازی را به اسنپ‌شات خواسته‌شده بازمی‌گرداند.
func (p *Provider) RevertSnapshot(ctx context.Context, id, name string) (*provider.OpResult, error) {
	startedAt := time.Now()
	snapName := strings.TrimSpace(name)
	if snapName == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "snapshot name is required", false, nil)
	}

	vmObj, mvm, err := p.loadVMProperties(ctx, id, []string{"summary", "snapshot"})
	if err != nil {
		return nil, err
	}
	if p.isTemplate(mvm.Summary.Config.Name, mvm.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot revert snapshot on a template", false, nil)
	}

	if _, err := vmObj.FindSnapshot(ctx, snapName); err != nil {
		return nil, provider.NewError(provider.ErrInvalidState, fmt.Sprintf("snapshot %q not found", snapName), false, err)
	}

	// suppressPowerOn=true از روشن شدن ناخواستهٔ VM پس از Revert جلوگیری می‌کند.
	task, err := vmObj.RevertToSnapshot(ctx, snapName, true)
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to revert snapshot %q", snapName))
	}
	return waitTask(ctx, task, "revert_snapshot", startedAt)
}

// DeleteSnapshot اسنپ‌شات مشخص‌شده را حذف می‌کند (قابلیت P1 در Plan B).
func (p *Provider) DeleteSnapshot(ctx context.Context, id, name string) (*provider.OpResult, error) {
	startedAt := time.Now()
	snapName := strings.TrimSpace(name)
	if snapName == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "snapshot name is required", false, nil)
	}

	vmObj, mvm, err := p.loadVMProperties(ctx, id, []string{"summary", "snapshot"})
	if err != nil {
		return nil, err
	}
	if p.isTemplate(mvm.Summary.Config.Name, mvm.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, "cannot delete snapshot on a template", false, nil)
	}

	if _, err := vmObj.FindSnapshot(ctx, snapName); err != nil {
		return nil, provider.NewError(provider.ErrInvalidState, fmt.Sprintf("snapshot %q not found", snapName), false, err)
	}

	task, err := vmObj.RemoveSnapshot(ctx, snapName, false, nil)
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to delete snapshot %q", snapName))
	}
	return waitTask(ctx, task, "delete_snapshot", startedAt)
}

func (p *Provider) loadVMProperties(ctx context.Context, id string, props []string) (*object.VirtualMachine, *mo.VirtualMachine, error) {
	nativeID, err := parseNativeID(id)
	if err != nil {
		return nil, nil, err
	}

	client, err := p.ensureClient(ctx)
	if err != nil {
		return nil, nil, err
	}

	ref := types.ManagedObjectReference{
		Type:  "VirtualMachine",
		Value: nativeID,
	}
	vmObj := object.NewVirtualMachine(client.Client, ref)

	var mvm mo.VirtualMachine
	if err := vmObj.Properties(ctx, ref, props, &mvm); err != nil {
		return nil, nil, mapError(err, fmt.Sprintf("vm %q not found", id))
	}
	return vmObj, &mvm, nil
}

func flattenSnapshotTree(nodes []types.VirtualMachineSnapshotTree, currentVal string, out *[]provider.Snapshot) {
	for _, n := range nodes {
		*out = append(*out, provider.Snapshot{
			Name:        n.Name,
			Description: n.Description,
			CreatedAt:   n.CreateTime.UTC(),
			IsCurrent:   currentVal != "" && n.Snapshot.Value == currentVal,
		})
		if len(n.ChildSnapshotList) > 0 {
			flattenSnapshotTree(n.ChildSnapshotList, currentVal, out)
		}
	}
}

func snapshotNameExists(nodes []types.VirtualMachineSnapshotTree, name string) bool {
	for _, n := range nodes {
		if n.Name == name {
			return true
		}
		if len(n.ChildSnapshotList) > 0 && snapshotNameExists(n.ChildSnapshotList, name) {
			return true
		}
	}
	return false
}
