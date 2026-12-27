package behavior_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestWaitHonorsCancellationDuringItsFinalObservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
	got, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
		cancel()
		return "last observation", "active", nil
	})
	if got != "last observation" || !errors.Is(err, context.Canceled) ||
		!strings.Contains(err.Error(), "resource-id") || !strings.Contains(err.Error(), "active") {
		t.Fatalf("wait returned %q, %v", got, err)
	}
}

func TestWaitStopsOnAnAuthenticationTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
		mintErr := errors.Join(k0rdent.ErrTokenMint, k0rdent.ErrAttemptTimeout)
		var polls int
		value, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
			polls++
			if polls == 1 {
				return "last observation", "creating", nil
			}
			return "", "", mintErr
		})

		if polls != 2 || value != "last observation" || !errors.Is(err, mintErr) ||
			errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), `last state "creating"`) {
			t.Fatalf("after %d polls got %q, %v, want the last observation and the mint failure", polls, value, err)
		}
	})
}

func TestWaitPollsAgainAfterAReadAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
		var polls int
		value, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
			polls++
			if polls == 1 {
				return "", "", k0rdent.ErrAttemptTimeout
			}
			return "final observation", "active", nil
		})

		if err != nil || polls != 2 || value != "final observation" {
			t.Fatalf("after %d polls got %q, %v, want the final active observation", polls, value, err)
		}
	})
}
