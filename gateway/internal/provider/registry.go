package provider

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Registry مخزن مرکزی و امن در برابر هم‌زمانی برای ثبت و بازیابی Providerهاست.
// افزودن Provider سوم فقط با Register انجام می‌شود و Handlerهای HTTP تغییری نمی‌کنند.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry یک رجیستری خالی می‌سازد.
func NewRegistry() *Registry {
	return &Registry{
		providers: make(map[string]Provider),
	}
}

// Register یک Provider جدید را با نام نرمال‌شده (حروف کوچک) ثبت می‌کند.
func (r *Registry) Register(p Provider) error {
	if p == nil {
		return fmt.Errorf("cannot register nil provider")
	}
	name := strings.ToLower(strings.TrimSpace(p.Name()))
	if name == "" {
		return fmt.Errorf("provider name cannot be empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.providers[name]; exists {
		return fmt.Errorf("provider %q already registered", name)
	}
	r.providers[name] = p
	return nil
}

// Get بر اساس نام (مثلاً "proxmox" یا "esxi") Provider مربوطه را برمی‌گرداند.
func (r *Registry) Get(name string) (Provider, error) {
	key := strings.ToLower(strings.TrimSpace(name))

	r.mu.RLock()
	defer r.mu.RUnlock()

	p, ok := r.providers[key]
	if !ok {
		return nil, NewError(
			ErrProviderUnavailable,
			fmt.Sprintf("provider %q is not registered", key),
			false,
			nil,
		)
	}
	return p, nil
}

// List نام تمام Providerهای ثبت‌شده را به ترتیب حروف الفبا برمی‌گرداند.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.providers))
	for name := range r.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}