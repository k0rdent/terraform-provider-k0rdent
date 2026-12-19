package testwait

import (
	"context"
	"time"
)

func Until(ctx context.Context, interval time.Duration, ready func() bool) bool {
	return until(ctx, interval, func(context.Context) bool { return ready() })
}

func Within(ctx context.Context, limit, interval time.Duration, ready func(context.Context) bool) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return until(ctx, interval, ready)
}

func until(ctx context.Context, interval time.Duration, ready func(context.Context) bool) bool {
	for delay := time.Duration(0); pause(ctx, delay); delay = interval {
		if ready(ctx) && ctx.Err() == nil {
			return true
		}
	}
	return false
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
