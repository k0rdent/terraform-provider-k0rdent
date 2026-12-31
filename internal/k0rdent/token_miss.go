package k0rdent

import (
	"context"
	"errors"
	"sync/atomic"
)

type tokenMissKey struct{}

// WithTokenMiss tracks requests under ctx that weren't sent because they
// couldn't get an access token. The returned function reports whether any
// request missed a token.
func WithTokenMiss(ctx context.Context) (context.Context, func() bool) {
	missed := new(atomic.Bool)
	return context.WithValue(ctx, tokenMissKey{}, missed), missed.Load
}

// ReportTokenMiss makes the report WithTokenMiss reads. It does nothing for a
// context without one.
func ReportTokenMiss(ctx context.Context) {
	if missed, ok := ctx.Value(tokenMissKey{}).(*atomic.Bool); ok {
		missed.Store(true)
	}
}

// getOrReport is get for a request. A caller that was cancelled no longer needs
// the token, but one whose own deadline passed still went without.
func (c *tokenCache) getOrReport(ctx context.Context) (string, error) {
	token, err := c.get(ctx)
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		ReportTokenMiss(ctx)
	}
	return token, err
}
