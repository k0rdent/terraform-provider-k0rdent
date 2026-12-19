package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The platform can answer a valid token with a 403 that names no reason for a
// few seconds in the middle of a long operation, then 200 again. A wait the
// provider runs after one of its own writes was accepted keeps polling through
// such answers for up to forbiddenGrace in a row. Writes, a 403 that names a
// reason or details, and reads outside these waits still fail at once.
const forbiddenGrace = 60 * time.Second

func afterAcceptedWrite[T any](cfg waitConfig, read stateRead[T]) stateRead[T] {
	return func(ctx context.Context) (*T, *http.Response, []byte, error) {
		body, resp, raw, err := read(ctx)
		for since := time.Now(); err == nil && body == nil && unexplainedForbidden(resp, raw) && time.Since(since) < forbiddenGrace; {
			tflog.Info(ctx, "the platform answered 403 with no reason while the provider waited on its own change, so it reads again",
				withRequestID(map[string]any{"forbidden_for": time.Since(since).String()}, resp, raw))
			if sleepOrCancel(ctx, cfg.pollInterval()) == nil {
				got, response, data, readErr := read(ctx)
				if readErr == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					body, resp, raw, err = got, response, data, readErr
					continue
				}
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, resp, raw, forbiddenAtDeadline{k0rdent.NewAPIError(resp, raw), time.Since(since)}
			}
			break
		}
		return body, resp, raw, err
	}
}

func unexplainedForbidden(resp *http.Response, raw []byte) bool {
	if statusOf(resp) != http.StatusForbidden {
		return false
	}
	api := k0rdent.NewAPIError(resp, raw)
	if api.Reason != "" || len(api.Details) != 0 {
		return false
	}
	message := strings.TrimSpace(api.Message)
	if message == "" {
		message = strings.TrimSpace(string(raw))
	}
	return message == "" || strings.EqualFold(message, http.StatusText(http.StatusForbidden))
}
