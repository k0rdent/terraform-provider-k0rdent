package provider

import (
	"context"
	"errors"
)

func interruptedRun(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded)
}
