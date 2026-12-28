package esxi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
)

var _ provider.Provider = (*Provider)(nil)

type Provider struct {
	cfg              config.ESXiConfig
	sdkURL           *url.URL
	allowedTemplates map[string]struct{}
	mu               sync.Mutex
	client           *govmomi.Client
}

// New آدرس SDK، اعتبارنامه و فهرست تمپلیت‌های مجاز (برای تشخیص Golden VM در ESXi مستقل) را آماده می‌کند.
func New(cfg config.ESXiConfig, allowedTemplates []string) (*Provider, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, fmt.Errorf("esxi URL is empty")
	}

	u, err := soap.ParseURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid esxi URL: %w", err)
	}
	u.User = url.UserPassword(cfg.User, cfg.Password.Value())

	tplSet := make(map[string]struct{}, len(allowedTemplates))
	for _, t := range allowedTemplates {
		if trimmed := strings.ToLower(strings.TrimSpace(t)); trimmed != "" {
			tplSet[trimmed] = struct{}{}
		}
	}

	return &Provider{
		cfg:              cfg,
		sdkURL:           u,
		allowedTemplates: tplSet,
	}, nil
}

func (p *Provider) Name() string { return "esxi" }

// ensureClient نشست فعال govmomi را برمی‌گرداند و در صورت انقضا/قطع، مجدد لاگین می‌کند.
func (p *Provider) ensureClient(ctx context.Context) (*govmomi.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.client != nil {
		if session, err := p.client.SessionManager.UserSession(ctx); err == nil && session != nil {
			return p.client, nil
		}
		_ = p.client.Logout(ctx)
		p.client = nil
	}

	uCopy := *p.sdkURL
	client, err := govmomi.NewClient(ctx, &uCopy, p.cfg.Insecure)
	if err != nil {
		return nil, mapError(err, "failed to connect to esxi")
	}

	p.client = client
	return p.client, nil
}

// Close هنگام Graceful Shutdown نشست ESXi را تمیز می‌بندد.
func (p *Provider) Close(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		_ = p.client.Logout(ctx)
		p.client = nil
	}
}

// Health نشست ESXi و دسترسی به ha-datacenter را بررسی می‌کند.
func (p *Provider) Health(ctx context.Context) error {
	client, err := p.ensureClient(ctx)
	if err != nil {
		return err
	}
	finder := find.NewFinder(client.Client, true)
	if _, err := finder.DefaultDatacenter(ctx); err != nil {
		return mapError(err, "failed to access esxi datacenter")
	}
	return nil
}

// ListVMs با ContainerView تمام VMها را در یک درخواست سبک از ha-datacenter می‌خواند.
func (p *Provider) ListVMs(ctx context.Context) ([]provider.VM, error) {
	client, err := p.ensureClient(ctx)
	if err != nil {
		return nil, err
	}

	finder := find.NewFinder(client.Client, true)
	dc, err := finder.DefaultDatacenter(ctx)
	if err != nil {
		return nil, mapError(err, "failed to load esxi datacenter")
	}

	m := view.NewManager(client.Client)
	v, err := m.CreateContainerView(ctx, dc.Reference(), []string{"VirtualMachine"}, true)
	if err != nil {
		return nil, mapError(err, "failed to create esxi vm view")
	}
	defer func() { _ = v.Destroy(ctx) }()

	var rawVMs []mo.VirtualMachine
	if err := v.Retrieve(ctx, []string{"VirtualMachine"}, []string{"summary"}, &rawVMs); err != nil {
		return nil, mapError(err, "failed to retrieve esxi vms")
	}

	vms := make([]provider.VM, 0, len(rawVMs))
	for _, vm := range rawVMs {
		vms = append(vms, p.toCommonVM(vm))
	}
	return vms, nil
}

// GetVM مشخصات یک VM را با شناسهٔ استاندارد (مثل esxi:3) می‌خواند.
func (p *Provider) GetVM(ctx context.Context, id string) (*provider.VM, error) {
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

	var mvm mo.VirtualMachine
	if err := vmObj.Properties(ctx, ref, []string{"summary"}, &mvm); err != nil {
		return nil, mapError(err, fmt.Sprintf("vm %q not found", id))
	}

	common := p.toCommonVM(mvm)
	return &common, nil
}

// --- توابع کمکی یکسان‌سازی ---

// isTemplate در ESXi مستقل علاوه بر پرچم بومی Template، پیشوند tpl- و لیست allowed_templates را هم بررسی می‌کند.
func (p *Provider) isTemplate(name string, nativeTemplate bool) bool {
	if nativeTemplate {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(lower, "tpl-") {
		return true
	}
	_, ok := p.allowedTemplates[lower]
	return ok
}

func (p *Provider) toCommonVM(vm mo.VirtualMachine) provider.VM {
	return provider.VM{
		ID:         fmt.Sprintf("esxi:%s", vm.Reference().Value),
		Name:       vm.Summary.Config.Name,
		Provider:   "esxi",
		PowerState: mapPowerState(vm.Summary.Runtime.PowerState),
		CPU:        int(vm.Summary.Config.NumCpu),
		RAMMB:      int(vm.Summary.Config.MemorySizeMB),
		IsTemplate: p.isTemplate(vm.Summary.Config.Name, vm.Summary.Config.Template),
	}
}

func mapPowerState(state types.VirtualMachinePowerState) provider.PowerState {
	switch state {
	case types.VirtualMachinePowerStatePoweredOn:
		return provider.PowerRunning
	case types.VirtualMachinePowerStateSuspended:
		return provider.PowerSuspended
	default:
		return provider.PowerStopped
	}
}

func parseNativeID(id string) (string, error) {
	raw := strings.TrimSpace(id)
	if strings.Contains(raw, ":") {
		parts := strings.SplitN(raw, ":", 2)
		if parts[0] != "esxi" || strings.TrimSpace(parts[1]) == "" {
			return "", provider.NewError(provider.ErrVMNotFound, fmt.Sprintf("invalid esxi vm id %q", id), false, nil)
		}
		raw = strings.TrimSpace(parts[1])
	}
	if raw == "" {
		return "", provider.NewError(provider.ErrVMNotFound, "empty esxi vm id", false, nil)
	}
	return raw, nil
}

func mapError(err error, fallbackMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return provider.NewError(provider.ErrTimeout, "esxi request timed out", true, err)
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "managedobjectnotfound") ||
		strings.Contains(msg, "already been deleted") ||
		strings.Contains(msg, "not been completely created") ||
		strings.Contains(msg, "not found"):
		return provider.NewError(provider.ErrVMNotFound, fallbackMsg, false, err)
	case strings.Contains(msg, "invalidpowerstate") ||
		strings.Contains(msg, "cannot be performed in the current state") ||
		strings.Contains(msg, "toolsunavailable") ||
		strings.Contains(msg, "vmware tools is not running"):
		return provider.NewError(provider.ErrInvalidState, fallbackMsg, false, err)
	case strings.Contains(msg, "duplicatename") ||
		strings.Contains(msg, "filealreadyexists") ||
		strings.Contains(msg, "already exists"):
		return provider.NewError(provider.ErrNameConflict, fallbackMsg, false, err)
	case strings.Contains(msg, "invalidlogin") ||
		strings.Contains(msg, "incorrect user name or password") ||
		strings.Contains(msg, "no permission"):
		return provider.NewError(provider.ErrAuthFailed, "esxi authentication failed", false, err)
	case strings.Contains(msg, "restrictedversion") ||
		strings.Contains(msg, "license or esxi version prohibits"):
		return provider.NewError(provider.ErrProviderReadOnly, "esxi license is read-only", false, err)
	case strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "i/o timeout"):
		return provider.NewError(provider.ErrProviderUnavailable, "esxi host is unreachable", true, err)
	default:
		return provider.NewError(provider.ErrInternal, fallbackMsg, false, err)
	}
}

/*
	func (p *Provider) Reconfigure(context.Context, string, provider.ResourceSpec) (*provider.OpResult, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

	func (p *Provider) Power(context.Context, string, provider.PowerAction) (*provider.OpResult, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

	func (p *Provider) CreateSnapshot(context.Context, string, provider.SnapshotRequest) (*provider.OpResult, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

	func (p *Provider) ListSnapshots(context.Context, string) ([]provider.Snapshot, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

	func (p *Provider) RevertSnapshot(context.Context, string, string) (*provider.OpResult, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

	func (p *Provider) DeleteSnapshot(context.Context, string, string) (*provider.OpResult, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

func (p *Provider) DeleteVM(context.Context, string) (*provider.OpResult, error) {
	return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
}
*/
