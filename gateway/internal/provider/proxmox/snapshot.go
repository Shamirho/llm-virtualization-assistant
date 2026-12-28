package proxmox

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/provider"
)

type pveSnapshot struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parent      string `json:"parent"`
	Snaptime    int64  `json:"snaptime"`
	VMState     int    `json:"vmstate"`
}

// ListSnapshots فهرست اسنپ‌شات‌های VM را می‌خواند و رکورد مجازی "current" در Proxmox را یکسان‌سازی می‌کند.
func (p *Provider) ListSnapshots(ctx context.Context, id string) ([]provider.Snapshot, error) {
	vmid, err := parseVMID(id)
	if err != nil {
		return nil, err
	}

	// اطمینان از وجود VM برای برگرداندن خطای یکسان VM_NOT_FOUND
	if _, err := p.loadVM(ctx, vmid, id); err != nil {
		return nil, err
	}

	rawSnaps, err := p.listRawSnapshots(ctx, vmid)
	if err != nil {
		return nil, err
	}

	// در Proxmox یک رکورد مجازی به نام "current" وجود دارد که فیلد parent آن، اسنپ‌شات فعال فعلی را نشان می‌دهد.
	var currentParent string
	for _, s := range rawSnaps {
		if s.Name == "current" {
			currentParent = s.Parent
			break
		}
	}

	out := make([]provider.Snapshot, 0, len(rawSnaps))
	for _, s := range rawSnaps {
		if s.Name == "current" {
			continue
		}
		var createdAt time.Time
		if s.Snaptime > 0 {
			createdAt = time.Unix(s.Snaptime, 0).UTC()
		}
		out = append(out, provider.Snapshot{
			Name:        s.Name,
			Description: s.Description,
			CreatedAt:   createdAt,
			IsCurrent:   currentParent != "" && s.Name == currentParent,
		})
	}
	return out, nil
}

// CreateSnapshot اسنپ‌شات جدید همیشه بدون ذخیرهٔ RAM (vmstate=0) می‌سازد.
func (p *Provider) CreateSnapshot(ctx context.Context, id string, req provider.SnapshotRequest) (*provider.OpResult, error) {
	startedAt := time.Now()
	snapName := strings.TrimSpace(req.Name)
	if snapName == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "snapshot name is required", false, nil)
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
		return nil, provider.NewError(provider.ErrInvalidState, "cannot create snapshot on a template", false, nil)
	}

	existing, err := p.listRawSnapshots(ctx, vmid)
	if err != nil {
		return nil, err
	}
	for _, s := range existing {
		if s.Name == snapName {
			return nil, provider.NewError(provider.ErrNameConflict, fmt.Sprintf("snapshot %q already exists", snapName), false, nil)
		}
	}

	payload := map[string]any{
		"snapname":    snapName,
		"description": req.Description,
		"vmstate":     0, // همیشه بدون حافظه مطابق قرارداد یکسان‌سازی
	}

	var upid goproxmox.UPID
	path := fmt.Sprintf("/nodes/%s/qemu/%d/snapshot", p.cfg.Node, vmid)
	if err := p.client.Post(ctx, path, payload, &upid); err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to create snapshot %q", snapName))
	}

	return waitTask(ctx, goproxmox.NewTask(upid, p.client), "create_snapshot", startedAt)
}

// RevertSnapshot ماشین مجازی را به اسنپ‌شات مشخص‌شده بازمی‌گرداند.
func (p *Provider) RevertSnapshot(ctx context.Context, id, name string) (*provider.OpResult, error) {
	startedAt := time.Now()
	snapName := strings.TrimSpace(name)
	if snapName == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "snapshot name is required", false, nil)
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
		return nil, provider.NewError(provider.ErrInvalidState, "cannot revert snapshot on a template", false, nil)
	}

	if err := p.ensureSnapshotExists(ctx, vmid, snapName); err != nil {
		return nil, err
	}

	var upid goproxmox.UPID
	path := fmt.Sprintf("/nodes/%s/qemu/%d/snapshot/%s/rollback", p.cfg.Node, vmid, url.PathEscape(snapName))
	if err := p.client.Post(ctx, path, nil, &upid); err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to revert snapshot %q", snapName))
	}

	return waitTask(ctx, goproxmox.NewTask(upid, p.client), "revert_snapshot", startedAt)
}

// DeleteSnapshot یک اسنپ‌شات را حذف می‌کند (قابلیت P1 در Plan B).
func (p *Provider) DeleteSnapshot(ctx context.Context, id, name string) (*provider.OpResult, error) {
	startedAt := time.Now()
	snapName := strings.TrimSpace(name)
	if snapName == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "snapshot name is required", false, nil)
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
		return nil, provider.NewError(provider.ErrInvalidState, "cannot delete snapshot on a template", false, nil)
	}

	if err := p.ensureSnapshotExists(ctx, vmid, snapName); err != nil {
		return nil, err
	}

	var upid goproxmox.UPID
	path := fmt.Sprintf("/nodes/%s/qemu/%d/snapshot/%s", p.cfg.Node, vmid, url.PathEscape(snapName))
	if err := p.client.Delete(ctx, path, &upid); err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to delete snapshot %q", snapName))
	}

	return waitTask(ctx, goproxmox.NewTask(upid, p.client), "delete_snapshot", startedAt)
}

func (p *Provider) loadVM(ctx context.Context, vmid int, originalID string) (*goproxmox.VirtualMachine, error) {
	node, err := p.client.Node(ctx, p.cfg.Node)
	if err != nil {
		return nil, mapError(err, "failed to load proxmox node")
	}
	vm, err := node.VirtualMachine(ctx, vmid)
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("vm %q not found", originalID))
	}
	return vm, nil
}

func (p *Provider) listRawSnapshots(ctx context.Context, vmid int) ([]pveSnapshot, error) {
	var rawSnaps []pveSnapshot
	path := fmt.Sprintf("/nodes/%s/qemu/%d/snapshot", p.cfg.Node, vmid)
	if err := p.client.Get(ctx, path, &rawSnaps); err != nil {
		return nil, mapError(err, "failed to list proxmox snapshots")
	}
	return rawSnaps, nil
}

func (p *Provider) ensureSnapshotExists(ctx context.Context, vmid int, snapName string) error {
	snaps, err := p.listRawSnapshots(ctx, vmid)
	if err != nil {
		return err
	}
	for _, s := range snaps {
		if s.Name != "current" && s.Name == snapName {
			return nil
		}
	}
	return provider.NewError(provider.ErrInvalidState, fmt.Sprintf("snapshot %q not found", snapName), false, nil)
}
