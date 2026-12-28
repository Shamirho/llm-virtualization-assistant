package proxmox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"

	"vm-assistant/gateway/internal/provider"
)

// waitTask وضعیت یک UPID را در Proxmox با Backoff تدریجی تا اتمام یا پایان Context پیگیری می‌کند.
// اگر مهلت زمانی (Timeout ۱۲۰ یا ۳۰۰ ثانیه) سر برسد، به‌جای خطا، وضعیت pending همراه با TaskID برمی‌گرداند.
func waitTask(ctx context.Context, task *goproxmox.Task, opName string, startedAt time.Time) (*provider.OpResult, error) {
	if task == nil {
		return nil, provider.NewError(provider.ErrInternal, fmt.Sprintf("proxmox returned nil task for %s", opName), false, nil)
	}

	upid := string(task.UPID)
	interval := 500 * time.Millisecond
	const maxInterval = 3 * time.Second

	for {
		if err := task.Ping(ctx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return &provider.OpResult{
					TaskID:     upid,
					State:      provider.OpPending,
					DurationMS: time.Since(startedAt).Milliseconds(),
				}, nil
			}
			return nil, mapError(err, fmt.Sprintf("failed to poll proxmox task %s", upid))
		}

		if task.IsCompleted {
			if task.IsSuccessful || strings.EqualFold(task.ExitStatus, "OK") {
				return &provider.OpResult{
					TaskID:     upid,
					State:      provider.OpSucceeded,
					DurationMS: time.Since(startedAt).Milliseconds(),
				}, nil
			}
			return nil, mapTaskFailure(opName, task.ExitStatus)
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &provider.OpResult{
					TaskID:     upid,
					State:      provider.OpPending,
					DurationMS: time.Since(startedAt).Milliseconds(),
				}, nil
			}
			return nil, provider.NewError(provider.ErrTimeout, fmt.Sprintf("proxmox %s canceled", opName), true, ctx.Err())
		case <-timer.C:
			// افزایش پلکانی فاصلهٔ Polling تا سقف ۳ ثانیه برای کاهش بار API
			interval *= 2
			if interval > maxInterval {
				interval = maxInterval
			}
		}
	}
}

// mapTaskFailure خطای خروجی Taskهای Proxmox (exitstatus) را به کدهای استاندارد Gateway نگاشت می‌کند.
func mapTaskFailure(opName, exitStatus string) error {
	msg := strings.ToLower(exitStatus)
	switch {
	case strings.Contains(msg, "guest agent") ||
		strings.Contains(msg, "powerdown failed") ||
		strings.Contains(msg, "vm quit") ||
		strings.Contains(msg, "already running") ||
		strings.Contains(msg, "not running"):
		return provider.NewError(
			provider.ErrInvalidState,
			fmt.Sprintf("proxmox %s failed due to VM state or missing guest tools: %s", opName, exitStatus),
			false,
			nil,
		)
	case strings.Contains(msg, "already exists"):
		return provider.NewError(provider.ErrNameConflict, exitStatus, false, nil)
	case strings.Contains(msg, "timeout"):
		return provider.NewError(provider.ErrTimeout, fmt.Sprintf("proxmox %s task timed out: %s", opName, exitStatus), true, nil)
	default:
		return provider.NewError(provider.ErrInternal, fmt.Sprintf("proxmox %s failed: %s", opName, exitStatus), false, nil)
	}
}
