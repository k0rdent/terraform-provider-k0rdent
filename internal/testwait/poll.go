package testwait

import (
	"context"
	"time"
)

func Until(ctx context.Context, interval time.Duration, ready func() bool) bool {
	for delay := time.Duration(0); pause(ctx, delay); delay = interval {
		if ready() {
			return true
		}
	}
	return false
}

func Within(ctx context.Context, limit, interval time.Duration, ready func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return Until(ctx, interval, ready)
}

func Retry(ctx context.Context, attempts int, initialDelay time.Duration, check func(attempt int) (bool, time.Duration)) bool {
	delay := initialDelay
	for attempt := 1; attempt <= attempts && pause(ctx, delay); attempt++ {
		done, nextDelay := check(attempt)
		if done {
			return true
		}
		delay = nextDelay
	}
	return false
}

func pause(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil || delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
