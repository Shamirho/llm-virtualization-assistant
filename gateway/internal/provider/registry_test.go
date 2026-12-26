package provider

import (
	"context"
	"errors"
	"testing"
)

// تضمین زمان کامپایل: اگر هر متدی از Provider جا بیفتد، کد اصلاً کامپایل نمی‌شود.
var _ Provider = (*mockProvider)(nil)

type mockProvider struct {
	name string
	vms  map[string]VM
}

func newMockProvider(name string) *mockProvider {
	return &mockProvider{
		name: name,
		vms: map[string]VM{
			name + ":101": {
				ID:         name + ":101",
				Name:       "app-01",
				Provider:   name,
				PowerState: PowerStopped,
				CPU:        1,
				RAMMB:      512,
			},
		},
	}
}

func (m *mockProvider) Name() string                  { return m.name }
func (m *mockProvider) Health(context.Context) error  { return nil }
func (m *mockProvider) ListVMs(context.Context) ([]VM, error) {
	out := make([]VM, 0, len(m.vms))
	for _, vm := range m.vms {
		out = append(out, vm)
	}
	return out, nil
}
func (m *mockProvider) GetVM(_ context.Context, id string) (*VM, error) {
	vm, ok := m.vms[id]
	if !ok {
		return nil, NewError(ErrVMNotFound, "vm not found", false, nil)
	}
	return &vm, nil
}
func (m *mockProvider) CloneVM(_ context.Context, req CloneRequest) (*OpResult, error) {
	return &OpResult{VMID: m.name + ":102", State: OpSucceeded}, nil
}
func (m *mockProvider) Reconfigure(_ context.Context, _ string, _ ResourceSpec) (*OpResult, error) {
	return &OpResult{State: OpSucceeded}, nil
}
func (m *mockProvider) Power(_ context.Context, _ string, _ PowerAction) (*OpResult, error) {
	return &OpResult{State: OpSucceeded}, nil
}
func (m *mockProvider) CreateSnapshot(_ context.Context, _ string, _ SnapshotRequest) (*OpResult, error) {
	return &OpResult{State: OpSucceeded}, nil
}
func (m *mockProvider) ListSnapshots(_ context.Context, _ string) ([]Snapshot, error) {
	return []Snapshot{}, nil
}
func (m *mockProvider) RevertSnapshot(_ context.Context, _, _ string) (*OpResult, error) {
	return &OpResult{State: OpSucceeded}, nil
}
func (m *mockProvider) DeleteSnapshot(_ context.Context, _, _ string) (*OpResult, error) {
	return &OpResult{State: OpSucceeded}, nil
}
func (m *mockProvider) DeleteVM(_ context.Context, _ string) (*OpResult, error) {
	return &OpResult{State: OpSucceeded}, nil
}

func TestRegistryAndMockProvider(t *testing.T) {
	reg := NewRegistry()

	if err := reg.Register(newMockProvider("proxmox")); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	// ثبت تکراری باید خطا بدهد
	if err := reg.Register(newMockProvider("Proxmox")); err == nil {
		t.Fatal("expected error for duplicate provider registration")
	}

	p, err := reg.Get("proxmox")
	if err != nil {
		t.Fatalf("expected provider, got error: %v", err)
	}

	vms, err := p.ListVMs(context.Background())
	if err != nil || len(vms) != 1 {
		t.Fatalf("expected 1 vm, got %d (err=%v)", len(vms), err)
	}

	// بررسی نگاشت خطای استاندارد VM_NOT_FOUND
	_, err = p.GetVM(context.Background(), "proxmox:999")
	pe, ok := AsProviderError(err)
	if !ok || pe.Code != ErrVMNotFound {
		t.Fatalf("expected VM_NOT_FOUND, got %v", err)
	}

	// بررسی دریافت Provider ثبت‌نشده
	_, err = reg.Get("unknown")
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Code != ErrProviderUnavailable {
		t.Fatalf("expected PROVIDER_UNAVAILABLE, got %v", err)
	}
}