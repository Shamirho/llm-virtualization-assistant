package proxmox

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
)

var _ provider.Provider = (*Provider)(nil)

type Provider struct {
	cfg    config.ProxmoxConfig
	client *goproxmox.Client
}

// New کلاینت go-proxmox را با احراز هویت API Token و تنظیم TLS می‌سازد.
func New(cfg config.ProxmoxConfig) (*Provider, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, fmt.Errorf("proxmox URL is empty")
	}

	baseURL := strings.TrimRight(cfg.URL, "/")
	if !strings.HasSuffix(baseURL, "/api2/json") {
		baseURL += "/api2/json"
	}

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: cfg.Insecure, // گواهی خودامضای آزمایشگاه
			},
		},
	}

	client := goproxmox.NewClient(
		baseURL,
		goproxmox.WithHTTPClient(httpClient),
		goproxmox.WithAPIToken(cfg.TokenID, cfg.TokenSecret.Value()),
	)

	return &Provider{
		cfg:    cfg,
		client: client,
	}, nil
}

func (p *Provider) Name() string { return "proxmox" }

// Health با خواندن نسخهٔ سرور، اتصال و اعتبار توکن را چک می‌کند.
func (p *Provider) Health(ctx context.Context) error {
	ver, err := p.client.Version(ctx)
	if err != nil {
		return mapError(err, "proxmox health check failed")
	}
	if ver == nil || ver.Version == "" {
		return provider.NewError(provider.ErrProviderUnavailable, "proxmox returned empty version", true, nil)
	}
	return nil
}

// ListVMs فهرست تمام ماشین‌های مجازی و Templateهای نود تنظیم‌شده را در قالب مدل مشترک برمی‌گرداند.
func (p *Provider) ListVMs(ctx context.Context) ([]provider.VM, error) {
	node, err := p.client.Node(ctx, p.cfg.Node)
	if err != nil {
		return nil, mapError(err, "failed to load proxmox node")
	}

	rawVMs, err := node.VirtualMachines(ctx)
	if err != nil {
		return nil, mapError(err, "failed to list proxmox vms")
	}

	vms := make([]provider.VM, 0, len(rawVMs))
	for _, vm := range rawVMs {
		vms = append(vms, toCommonVM(vm))
	}
	return vms, nil
}

// GetVM جزئیات یک VM را با شناسهٔ استاندارد (proxmox:101 یا 101) می‌خواند.
func (p *Provider) GetVM(ctx context.Context, id string) (*provider.VM, error) {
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

	common := toCommonVM(vm)
	return &common, nil
}

// --- توابع کمکی یکسان‌سازی ---

func toCommonVM(vm *goproxmox.VirtualMachine) provider.VM {
	return provider.VM{
		ID:         fmt.Sprintf("proxmox:%d", uint64(vm.VMID)),
		Name:       vm.Name,
		Provider:   "proxmox",
		PowerState: mapPowerState(vm.Status, vm.QMPStatus),
		CPU:        vm.CPUs,
		RAMMB:      int(vm.MaxMem / (1024 * 1024)), // تبدیل بایت به مگابایت
		IsTemplate: bool(vm.Template),
	}
}

func mapPowerState(status, qmpStatus string) provider.PowerState {
	if strings.EqualFold(qmpStatus, "paused") || strings.EqualFold(qmpStatus, "suspended") {
		return provider.PowerSuspended
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running":
		return provider.PowerRunning
	case "paused", "suspended":
		return provider.PowerSuspended
	default:
		return provider.PowerStopped
	}
}

func parseVMID(id string) (int, error) {
	raw := strings.TrimSpace(id)
	if strings.Contains(raw, ":") {
		parts := strings.SplitN(raw, ":", 2)
		if parts[0] != "proxmox" {
			return 0, provider.NewError(provider.ErrVMNotFound, fmt.Sprintf("invalid proxmox vm id %q", id), false, nil)
		}
		raw = parts[1]
	}
	vmid, err := strconv.Atoi(raw)
	if err != nil || vmid <= 0 {
		return 0, provider.NewError(provider.ErrVMNotFound, fmt.Sprintf("invalid proxmox vm id %q", id), false, err)
	}
	return vmid, nil
}

func mapError(err error, fallbackMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return provider.NewError(provider.ErrTimeout, "proxmox request timed out", true, err)
	}
	if errors.Is(err, goproxmox.ErrNotFound) {
		return provider.NewError(provider.ErrVMNotFound, fallbackMsg, false, err)
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "does not exist") || strings.Contains(msg, "404"):
		return provider.NewError(provider.ErrVMNotFound, fallbackMsg, false, err)
	case strings.Contains(msg, "already exists"):
		return provider.NewError(provider.ErrNameConflict, fallbackMsg, false, err)
	case strings.Contains(msg, "is running") ||
		strings.Contains(msg, "not running") ||
		strings.Contains(msg, "can't lock") ||
		strings.Contains(msg, "is locked") ||
		strings.Contains(msg, "not a template") ||
		strings.Contains(msg, "is a template"):
		return provider.NewError(provider.ErrInvalidState, fallbackMsg, false, err)
	case strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "permission"):
		return provider.NewError(provider.ErrAuthFailed, "proxmox authentication or permission failed", false, err)
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "no such host") || strings.Contains(msg, "i/o timeout"):
		return provider.NewError(provider.ErrProviderUnavailable, "proxmox host is unreachable", true, err)
	default:
		return provider.NewError(provider.ErrInternal, fallbackMsg, false, err)
	}
}

/*
// متدهای زیر در قدم‌های ۵ تا ۷ پیاده‌سازی می‌شوند.

	func (p *Provider) CloneVM(context.Context, provider.CloneRequest) (*provider.OpResult, error) {
		return nil, provider.NewError(provider.ErrInternal, "not implemented yet", false, nil)
	}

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
