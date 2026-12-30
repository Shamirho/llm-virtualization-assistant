package audit

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Record قالب استاندارد هر سطر JSONL در Audit Log است.
type Record struct {
	TS             string         `json:"ts"`
	RequestID      string         `json:"request_id"`
	Actor          string         `json:"actor"`
	Provider       string         `json:"provider,omitempty"`
	Op             string         `json:"op"`
	TargetID       string         `json:"target_id,omitempty"`
	PlanHash       string         `json:"plan_hash,omitempty"`
	Params         map[string]any `json:"params,omitempty"`
	Status         string         `json:"status"` // succeeded, pending, failed, denied
	ErrorCode      string         `json:"error_code,omitempty"`
	ProviderTaskID string         `json:"provider_task_id,omitempty"`
	DurationMS     int64          `json:"duration_ms"`
}

// Logger ثبت‌کنندهٔ ایمن در برابر هم‌زمانی (Append-Only JSONL) است.
type Logger struct {
	mu     sync.Mutex
	writer io.Writer
	file   *os.File
}

// NewFileLogger فایل Audit را به‌صورت Append-Only باز می‌کند (و در صورت نیاز پوشهٔ والد را می‌سازد).
func NewFileLogger(path string) (*Logger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &Logger{writer: f, file: f}, nil
}

// NewWriterLogger برای تست‌های واحد یا حالت بدون فایل (io.Discard) استفاده می‌شود.
func NewWriterLogger(w io.Writer) *Logger {
	if w == nil {
		w = io.Discard
	}
	return &Logger{writer: w}
}

// Close فایل Audit را هنگام خاموشی تمیز می‌بندد.
func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}

// Log یک رکورد را پس از ماسک کردن فیلدهای حساس به‌صورت یک سطر JSON ثبت می‌کند.
func (l *Logger) Log(rec Record) error {
	if l == nil {
		return nil
	}
	if rec.TS == "" {
		rec.TS = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if rec.Actor == "" {
		rec.Actor = "unknown"
	}
	if rec.Params != nil {
		rec.Params = MaskMap(rec.Params)
	}

	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.writer.Write(data)
	return err
}

var sensitiveKeywords = []string{
	"password",
	"secret",
	"token",
	"authorization",
	"api_key",
	"apikey",
	"private_key",
	"credential",
	"cookie",
}

// MaskMap به‌صورت بازگشتی تمام کلیدهای حساس را با "[REDACTED]" جایگزین می‌کند.
func MaskMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if isSensitiveKey(k) {
			out[k] = "[REDACTED]"
			continue
		}
		out[k] = maskValue(v)
	}
	return out
}

func maskValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return MaskMap(typed)
	case []any:
		res := make([]any, len(typed))
		for i, item := range typed {
			res[i] = maskValue(item)
		}
		return res
	default:
		return v
	}
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, kw := range sensitiveKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}