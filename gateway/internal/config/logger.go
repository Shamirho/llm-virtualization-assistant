package config

import (
	"io"
	"log/slog"
	"os"
	"strings"
)

// NewLogger یک لاگر ساخت‌یافته با خروجی JSON و فیلدهای استاندارد پروژه می‌سازد.
func NewLogger(levelStr string, out io.Writer) *slog.Logger {
	if out == nil {
		out = os.Stdout
	}

	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			// تغییر نام کلید پیش‌فرض "time" به "ts" مطابق استاندارد پروژه
			if a.Key == slog.TimeKey {
				a.Key = "ts"
			}
			return a
		},
	}

	handler := slog.NewJSONHandler(out, opts)
	return slog.New(handler).With("component", "gateway")
}