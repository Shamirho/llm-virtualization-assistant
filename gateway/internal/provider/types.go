package provider

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrorCode مجموعهٔ بستهٔ ۱۲ کد خطای استاندارد در Gateway است.
// هیچ خطای خام هایپروایزر نباید بیرون از این کدها به لایهٔ Python یا UI برسد.
type ErrorCode string

const (
	ErrVMNotFound          ErrorCode = "VM_NOT_FOUND"
	ErrTemplateNotFound    ErrorCode = "TEMPLATE_NOT_FOUND"
	ErrInvalidState        ErrorCode = "INVALID_STATE"
	ErrQuotaExceeded       ErrorCode = "QUOTA_EXCEEDED"
	ErrNameConflict        ErrorCode = "NAME_CONFLICT"
	ErrAuthFailed          ErrorCode = "AUTH_FAILED"
	ErrProviderReadOnly    ErrorCode = "PROVIDER_READ_ONLY"
	ErrTimeout             ErrorCode = "TIMEOUT"
	ErrProviderUnavailable ErrorCode = "PROVIDER_UNAVAILABLE"
	ErrPolicyDenied        ErrorCode = "POLICY_DENIED"
	ErrApprovalRequired    ErrorCode = "APPROVAL_REQUIRED"
	ErrInternal            ErrorCode = "INTERNAL"
)

// ProviderError ساختار یکسان خطا برای تمام Providerها و لایهٔ Policy است.
type ProviderError struct {
	Code      ErrorCode `json:"code"`
	Message   string    `json:"message"`
	Retryable bool      `json:"retryable"`
	Cause     error     `json:"-"` // فقط برای لاگ داخلی؛ به کلاینت سریالایز نمی‌شود
}

func (e *ProviderError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s (cause: %v)", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap امکان بررسی خطای ریشه‌ای با errors.Is و errors.As را فراهم می‌کند.
func (e *ProviderError) Unwrap() error {
	return e.Cause
}

// NewError سازندهٔ سریع برای ساخت خطای استاندارد.
func NewError(code ErrorCode, msg string, retryable bool, cause error) *ProviderError {
	return &ProviderError{
		Code:      code,
		Message:   msg,
		Retryable: retryable,
		Cause:     cause,
	}
}

// AsProviderError کمک می‌کند لایهٔ HTTP هر خطایی را به ProviderError تبدیل یا بررسی کند.
func AsProviderError(err error) (*ProviderError, bool) {
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}

// PowerState وضعیت یکسان‌شدهٔ توان VM در هر دو هایپروایزر.
type PowerState string

const (
	PowerRunning   PowerState = "running"
	PowerStopped   PowerState = "stopped"
	PowerSuspended PowerState = "suspended"
)

// PowerAction عملیات مجاز تغییر وضعیت توان VM.
type PowerAction string

const (
	ActionStart    PowerAction = "start"
	ActionShutdown PowerAction = "shutdown"
	ActionStop     PowerAction = "stop"
	ActionReboot   PowerAction = "reboot" // Plan B (P1)
)

// OpState وضعیت خروجی عملیات ناهمگام.
type OpState string

const (
	OpSucceeded OpState = "succeeded"
	OpPending   OpState = "pending" // وقتی زمان از ۱۲۰/۳۰۰ ثانیه بگذرد
	OpFailed    OpState = "failed"
)

// VM مدل یکپارچهٔ ماشین مجازی در هر دو هایپروایزر.
type VM struct {
	ID         string     `json:"id"`          // قالب استاندارد: provider:native-id (مثل proxmox:101)
	Name       string     `json:"name"`
	Provider   string     `json:"provider"`
	PowerState PowerState `json:"power_state"`
	CPU        int        `json:"cpu"`
	RAMMB      int        `json:"ram_mb"`
	IsTemplate bool       `json:"is_template"`
}

// ResourceSpec برای تغییر CPU و/یا RAM؛ اشاره‌گر بودن اجازه می‌دهد هرکدام اختیاری باشد.
type ResourceSpec struct {
	CPU   *int `json:"cpu,omitempty"`
	RAMMB *int `json:"ram_mb,omitempty"`
}

// CloneRequest ورودی عملیات کلون از Template همراه با تخصیص منابع.
type CloneRequest struct {
	Template  string       `json:"template"`
	Name      string       `json:"name"`
	Resources ResourceSpec `json:"resources"`
	Start     bool         `json:"start"`
}

// SnapshotRequest ورودی ساخت اسنپ‌شات (همیشه بدون حافظه / memory=false).
type SnapshotRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Snapshot مدل یکسان‌شدهٔ اسنپ‌شات در هر دو هایپروایزر.
type Snapshot struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
	IsCurrent   bool      `json:"is_current"`
}

// OpResult خروجی یکپارچهٔ عملیات تغییری.
type OpResult struct {
	VMID       string  `json:"vm_id,omitempty"` // در Clone مقداردهی می‌شود
	TaskID     string  `json:"task_id,omitempty"`
	State      OpState `json:"state"`
	Noop       bool    `json:"noop,omitempty"` // مثلاً Start روی VM روشن
	DurationMS int64   `json:"duration_ms"`
}

// Provider قرارداد یکپارچه (الگوی Adapter) برای تمام هایپروایزرها.
type Provider interface {
	Name() string
	Health(ctx context.Context) error
	ListVMs(ctx context.Context) ([]VM, error)
	GetVM(ctx context.Context, id string) (*VM, error)
	CloneVM(ctx context.Context, req CloneRequest) (*OpResult, error)
	Reconfigure(ctx context.Context, id string, spec ResourceSpec) (*OpResult, error)
	Power(ctx context.Context, id string, a PowerAction) (*OpResult, error)
	CreateSnapshot(ctx context.Context, id string, req SnapshotRequest) (*OpResult, error)
	ListSnapshots(ctx context.Context, id string) ([]Snapshot, error)
	RevertSnapshot(ctx context.Context, id, name string) (*OpResult, error)
	DeleteSnapshot(ctx context.Context, id, name string) (*OpResult, error) // P1 (Plan B)
	DeleteVM(ctx context.Context, id string) (*OpResult, error)
}