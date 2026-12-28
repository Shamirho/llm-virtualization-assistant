package esxi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"

	"vm-assistant/gateway/internal/provider"
)

// waitTask منتظر پایان شیء Task در govmomi می‌ماند و در صورت Timeout وضعیت pending برمی‌گرداند.
func waitTask(ctx context.Context, task *object.Task, opName string, startedAt time.Time) (*provider.OpResult, error) {
	if task == nil {
		return nil, provider.NewError(provider.ErrInternal, fmt.Sprintf("esxi returned nil task for %s", opName), false, nil)
	}

	taskID := task.Reference().Value
	if err := task.Wait(ctx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &provider.OpResult{
				TaskID:     taskID,
				State:      provider.OpPending,
				DurationMS: time.Since(startedAt).Milliseconds(),
			}, nil
		}
		return nil, mapError(err, fmt.Sprintf("esxi %s failed", opName))
	}

	return &provider.OpResult{
		TaskID:     taskID,
		State:      provider.OpSucceeded,
		DurationMS: time.Since(startedAt).Milliseconds(),
	}, nil
}

// waitForPowerState برای عملیاتی مثل ShutdownGuest که Task برنمی‌گردانند،
// وضعیت توان VM را با Backoff تا رسیدن به حالت هدف یا پایان مهلت Context بررسی می‌کند.
func waitForPowerState(
	ctx context.Context,
	vmObj *object.VirtualMachine,
	target types.VirtualMachinePowerState,
	opName string,
	startedAt time.Time,
) (*provider.OpResult, error) {
	interval := 500 * time.Millisecond
	const maxInterval = 3 * time.Second

	for {
		state, err := vmObj.PowerState(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return &provider.OpResult{
					State:      provider.OpPending,
					DurationMS: time.Since(startedAt).Milliseconds(),
				}, nil
			}
			return nil, mapError(err, fmt.Sprintf("failed to check vm power state during %s", opName))
		}

		if state == target {
			return &provider.OpResult{
				State:      provider.OpSucceeded,
				DurationMS: time.Since(startedAt).Milliseconds(),
			}, nil
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &provider.OpResult{
					State:      provider.OpPending,
					DurationMS: time.Since(startedAt).Milliseconds(),
				}, nil
			}
			return nil, provider.NewError(provider.ErrTimeout, fmt.Sprintf("esxi %s canceled", opName), true, ctx.Err())
		case <-timer.C:
			interval *= 2
			if interval > maxInterval {
				interval = maxInterval
			}
		}
	}
}
