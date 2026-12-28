package proxmox

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/provider"
)

// CloneVM از یک Template بومی Proxmox کلون کامل (full=1) می‌سازد، منابع را اعمال می‌کند و در صورت درخواست روشن می‌نماید.
func (p *Provider) CloneVM(ctx context.Context, req provider.CloneRequest) (*provider.OpResult, error) {
	startedAt := time.Now()

	newName := strings.TrimSpace(req.Name)
	tplRef := strings.TrimSpace(req.Template)
	if newName == "" || tplRef == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "template and name are required", false, nil)
	}
	if req.Resources.CPU != nil && *req.Resources.CPU <= 0 {
		return nil, provider.NewError(provider.ErrPolicyDenied, "cpu must be greater than 0", false, nil)
	}
	if req.Resources.RAMMB != nil && *req.Resources.RAMMB <= 0 {
		return nil, provider.NewError(provider.ErrPolicyDenied, "ram_mb must be greater than 0", false, nil)
	}

	node, err := p.client.Node(ctx, p.cfg.Node)
	if err != nil {
		return nil, mapError(err, "failed to load proxmox node")
	}

	rawVMs, err := node.VirtualMachines(ctx)
	if err != nil {
		return nil, mapError(err, "failed to list proxmox vms")
	}

	// بررسی یکتایی نام و یافتن Template مبدا (بر اساس نام، شناسهٔ استاندارد proxmox:105 یا عدد 105)
	var srcVM *goproxmox.VirtualMachine
	tplIDNum, hasNumericTpl := tryParseVMID(tplRef)
	for _, vm := range rawVMs {
		if strings.EqualFold(vm.Name, newName) {
			return nil, provider.NewError(provider.ErrNameConflict, fmt.Sprintf("vm with name %q already exists", newName), false, nil)
		}
		if strings.EqualFold(vm.Name, tplRef) || (hasNumericTpl && int(vm.VMID) == tplIDNum) {
			srcVM = vm
		}
	}

	if srcVM == nil {
		return nil, provider.NewError(provider.ErrTemplateNotFound, fmt.Sprintf("template %q not found", tplRef), false, nil)
	}
	if !bool(srcVM.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, fmt.Sprintf("source vm %q is not a template", tplRef), false, nil)
	}

	// ۱. دریافت شناسهٔ خالی بعدی از /cluster/nextid
	newID, err := p.nextVMID(ctx)
	if err != nil {
		return nil, err
	}
	newVMID := fmt.Sprintf("proxmox:%d", newID)

	// ۲. اجرای Full Clone
	payload := map[string]any{
		"newid": newID,
		"name":  newName,
		"full":  1,
	}
	if pool := strings.TrimSpace(p.cfg.Pool); pool != "" {
		payload["pool"] = pool
	}

	var upid goproxmox.UPID
	clonePath := fmt.Sprintf("/nodes/%s/qemu/%d/clone", p.cfg.Node, uint64(srcVM.VMID))
	if err := p.client.Post(ctx, clonePath, payload, &upid); err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to clone template %q", tplRef))
	}

	res, err := waitTask(ctx, goproxmox.NewTask(upid, p.client), "clone_vm", startedAt)
	if err != nil {
		return nil, err
	}
	res.VMID = newVMID
	if res.State == provider.OpPending {
		return res, nil
	}

	// ۳. اعمال CPU و RAM درخواستی روی VM تازه ساخته‌شده (که هنوز خاموش است)
	if req.Resources.CPU != nil || req.Resources.RAMMB != nil {
		cfgRes, err := p.Reconfigure(ctx, newVMID, req.Resources)
		if err != nil {
			return nil, err
		}
		if cfgRes.State == provider.OpPending {
			cfgRes.VMID = newVMID
			cfgRes.DurationMS = time.Since(startedAt).Milliseconds()
			return cfgRes, nil
		}
	}

	// ۴. روشن کردن VM در صورت درخواست
	if req.Start {
		pwrRes, err := p.Power(ctx, newVMID, provider.ActionStart)
		if err != nil {
			return nil, err
		}
		if pwrRes.State == provider.OpPending {
			pwrRes.VMID = newVMID
			pwrRes.DurationMS = time.Since(startedAt).Milliseconds()
			return pwrRes, nil
		}
	}

	res.DurationMS = time.Since(startedAt).Milliseconds()
	return res, nil
}

func (p *Provider) nextVMID(ctx context.Context) (int, error) {
	var raw any
	if err := p.client.Get(ctx, "/cluster/nextid", &raw); err != nil {
		return 0, mapError(err, "failed to allocate next proxmox vmid")
	}
	id, err := strconv.Atoi(strings.TrimSpace(fmt.Sprintf("%v", raw)))
	if err != nil || id <= 0 {
		return 0, provider.NewError(provider.ErrInternal, fmt.Sprintf("invalid nextid returned by proxmox: %v", raw), false, err)
	}
	return id, nil
}

func tryParseVMID(ref string) (int, bool) {
	id, err := parseVMID(ref)
	if err != nil {
		return 0, false
	}
	return id, true
}
