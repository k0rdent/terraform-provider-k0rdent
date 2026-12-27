package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

func (c waitConfig) long() time.Duration {
	if c.Long > 0 {
		return c.Long
	}
	return c.Timeout
}

// The contract says a failed cluster may still return to active. See docs/design/shared-lifecycle.md.
type provisionalFailure struct {
	err   error
	since time.Time
}

func (p provisionalFailure) Error() string { return p.err.Error() }
func (p provisionalFailure) Unwrap() error { return p.err }

var errWaitTimeout = errors.New("timed out waiting for the operation to settle")

var errWaitInterrupted = errors.New("interrupted while waiting for the operation to settle")

type stoppedWaiting struct {
	what        string
	waited      time.Duration
	interrupted bool
	last        string
	raise       string
	failing     error
}

func (e stoppedWaiting) Error() string {
	var b strings.Builder
	if e.interrupted {
		fmt.Fprintf(&b, "%s: the run was interrupted after %s waiting for %s",
			errWaitInterrupted, e.waited.Round(time.Second), e.what)
	} else {
		fmt.Fprintf(&b, "%s: waited %s for %s, which is as long as the timeout allows",
			errWaitTimeout, e.waited.Round(time.Second), e.what)
	}
	if e.failing != nil {
		fmt.Fprintf(&b, ". At the last read, %s", e.failing)
		return b.String()
	}
	if e.last != "" {
		fmt.Fprintf(&b, ". It was still `%s` at the last read", e.last)
	}
	b.WriteString(". The operation may still be running on the platform: the provider never " +
		"cancels one because it stopped waiting, so read the resource again before assuming it failed")
	if !e.interrupted {
		fmt.Fprintf(&b, ". Raise %s, or set %s, if this is normal for your landscape",
			e.raise, EnvVar(envOperationTimeout))
	}
	return b.String()
}

func (e stoppedWaiting) Is(target error) bool {
	return target == errWaitTimeout || (e.interrupted && target == errWaitInterrupted)
}

func stillRunning(err error) bool { return errors.Is(err, errWaitTimeout) }

func waitInterrupted(err error) bool { return errors.Is(err, errWaitInterrupted) }

func withLastState(err error, last string) error {
	var stopped stoppedWaiting
	if last == "" || !errors.As(err, &stopped) || stopped.last != "" {
		return err
	}
	stopped.last = last
	return stopped
}

func withFailure(err, failing error) error {
	var stopped stoppedWaiting
	if failing == nil || !errors.As(err, &stopped) {
		return err
	}
	stopped.failing = failing
	return stopped
}

func failedWhenStopped(err error) bool {
	var stopped stoppedWaiting
	return errors.As(err, &stopped) && stopped.failing != nil
}

func waitFor(ctx context.Context, cfg waitConfig, what string, probe func(context.Context) (bool, error)) error {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultOperationTimeout
	}
	// The resource's own timeouts may exceed operation_timeout, so don't cap them.
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	raise := cfg.Raise
	if raise == "" {
		raise = "the resource's `timeouts` block, or `operation_timeout` in the provider block"
	}

	started := time.Now()
	var failingSince time.Time
	stopped := func() error {
		return stoppedWaiting{
			what: what, waited: time.Since(started), raise: raise,
			interrupted: !errors.Is(ctx.Err(), context.DeadlineExceeded),
		}
	}
	for {
		done, err := probe(ctx)
		var provisional provisionalFailure
		switch {
		case errors.As(err, &provisional):
			since, expired := ageProvisionalFailure(failingSince, provisional, cfg.ProvisionalFailureWindow)
			if expired != nil {
				return expired
			}
			failingSince = since
		case err != nil && ctx.Err() != nil:
			return stopped()
		case err != nil:
			return err
		default:
			failingSince = time.Time{}
		}
		if done {
			return nil
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return stopped()
		case <-timer.C:
		}
	}
}

func ageProvisionalFailure(since time.Time, failure provisionalFailure, window time.Duration) (time.Time, error) {
	if since.IsZero() {
		since = time.Now()
	}
	if !failure.since.IsZero() && failure.since.Before(since) {
		since = failure.since
	}
	if held := time.Since(since); held >= window {
		return since, fmt.Errorf("%w, and stayed that way for %s", failure.err, held.Round(time.Second))
	}
	return since, nil
}

func unknownStateError(what, state string) error {
	return fmt.Errorf(
		"the platform reports the %s as %q, which this provider does not recognise. "+
			"Either the landscape is running a newer API than this provider was built "+
			"against, or the value is a typo upstream. Check the resource in the console",
		what, state)
}

func withTimeout(ctx context.Context, get func(context.Context, time.Duration) (time.Duration, diag.Diagnostics), fallback time.Duration, diags *diag.Diagnostics) (context.Context, context.CancelFunc) {
	d, ds := get(ctx, fallback)
	diags.Append(ds...)
	if d <= 0 {
		d = fallback
	}
	return context.WithTimeout(ctx, d)
}

func backoffCeiling(cfg waitConfig, n int, most time.Duration) time.Duration {
	d := cfg.Interval
	if d <= 0 {
		d = DefaultPollInterval
	}
	for i := 0; i < n && d < most; i++ {
		d *= 2
	}
	return min(d, most)
}
