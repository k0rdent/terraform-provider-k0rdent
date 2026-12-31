package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type waitConfig struct {
	Timeout                  time.Duration
	Long                     time.Duration
	ClusterUpdate            time.Duration
	Interval                 time.Duration
	ProvisionalFailureWindow time.Duration
	LeftoverWindow           time.Duration
	OwnedVPCWindow           time.Duration
	// ReferenceWindow is how long a replacement waits for an object that it names
	// and that the same apply can still create.
	ReferenceWindow  time.Duration
	OwnedVPCInterval time.Duration
	// OutageLimit is how long a destroy keeps trying in an outage. Zero is longestOutage.
	OutageLimit time.Duration
	// Outages is shared by the run's destroys. Without it each has its own.
	Outages *fullOutages
	Raise   string
}

func (s Settings) wait() waitConfig {
	return waitConfig{
		Timeout:                  s.OperationTimeout,
		Long:                     s.LongOperationTimeout,
		ClusterUpdate:            s.ClusterUpdateTimeout,
		Interval:                 s.PollInterval,
		ProvisionalFailureWindow: ProvisionalFailureWindow,
		LeftoverWindow:           DefaultLeftoverWindow,
		OwnedVPCWindow:           DefaultOwnedVPCWindow,
		ReferenceWindow:          DefaultReferenceWindow,
		OwnedVPCInterval:         DefaultOwnedVPCInterval,
		OutageLimit:              destroyOutageLimit,
		Outages:                  new(fullOutages),
	}
}

func (c waitConfig) long() time.Duration {
	if c.Long > 0 {
		return c.Long
	}
	return c.Timeout
}

func (c waitConfig) clusterUpdate() time.Duration {
	return cmp.Or(c.ClusterUpdate, c.Timeout)
}

// The contract says a failed cluster may still return to active. See docs/design/shared-lifecycle.md.
type provisionalFailure struct {
	err   error
	since time.Time
}

func (p provisionalFailure) Error() string { return p.err.Error() }
func (p provisionalFailure) Unwrap() error { return p.err }

type forbiddenAtDeadline struct {
	answer *k0rdent.APIError
	held   time.Duration
}

func (e forbiddenAtDeadline) Error() string {
	return fmt.Sprintf("reads were blocked for %s by %s before the wait stopped at the operation deadline",
		e.held.Round(time.Millisecond), e.answer)
}

var errWaitTimeout = errors.New("timed out waiting for the operation to settle")

var errWaitInterrupted = errors.New("interrupted while waiting for the operation to settle")

type stoppedWaiting struct {
	what        string
	waited      time.Duration
	interrupted bool
	last        string
	raise       string
	failing     error
	// answered reports a read that answered during the wait. A wait stopped
	// before one did knows only what came before it, such as the create's
	// own answer.
	answered bool
	// reserved reports a wait that stopped before its timeout to keep the
	// reserve a kept cluster create reads in. See keptFillReserve.
	reserved bool
}

// keptReserveRule says how much earlier than `timeouts.create` a kept
// cluster create's wait stops.
const keptReserveRule = "a tenth of the time left when the wait began, at most 10 seconds"

func (e stoppedWaiting) Error() string {
	var b strings.Builder
	if e.interrupted {
		fmt.Fprintf(&b, "%s: the run was interrupted after %s waiting for %s",
			errWaitInterrupted, e.waited.Round(time.Second), e.what)
	} else if e.reserved {
		fmt.Fprintf(&b, "%s: waited %s for %s, then stopped early to keep %s, for recording what a refresh reads",
			errWaitTimeout, e.waited.Round(time.Second), e.what, keptReserveRule)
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

func withReserve(err error) error {
	var stopped stoppedWaiting
	if !errors.As(err, &stopped) || stopped.interrupted {
		return err
	}
	stopped.reserved = true
	return stopped
}

func withAnswered(err error, answered bool) error {
	var stopped stoppedWaiting
	if !answered || !errors.As(err, &stopped) {
		return err
	}
	stopped.answered = true
	return stopped
}

// answerFailure is the failure an answer already in hand showed, such as a
// create's own verified response: the state it reported and the platform's
// failure.
type answerFailure struct {
	last    string
	failing error
}

// carriedInto gives a wait that stopped before any read answered the failure
// the answer before it showed. That wait then takes the failure path a read
// showing it would have, so an interrupt can't keep a create that already
// reported failure.
func (a answerFailure) carriedInto(err error) error {
	var stopped stoppedWaiting
	if !a.appliesTo(err) || !errors.As(err, &stopped) {
		return err
	}
	stopped.last, stopped.failing = a.last, a.failing
	return stopped
}

func (a answerFailure) appliesTo(err error) bool {
	var stopped stoppedWaiting
	return a.failing != nil && errors.As(err, &stopped) && !stopped.answered
}

func failedWhenStopped(err error) bool {
	var stopped stoppedWaiting
	return errors.As(err, &stopped) && stopped.failing != nil
}

func (c waitConfig) pollInterval() time.Duration {
	if c.Interval > 0 {
		return c.Interval
	}
	return DefaultPollInterval
}

type createPollKey struct{}

func createPollContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, createPollKey{}, true)
}

func retryCreatePoll(ctx context.Context, err error) bool {
	// Token mint retries already ran before the read could be sent. Preserve
	// the sign-in error so the create can explain how to keep the object.
	if ctx.Value(createPollKey{}) != true || errors.Is(err, k0rdent.ErrTokenMint) {
		return false
	}
	answer, ok := errors.AsType[*k0rdent.APIError](err)
	return ok && answer.StatusCode/100 == 5
}

func waitFor(ctx context.Context, cfg waitConfig, what string, probe func(context.Context) (bool, error)) error {
	interval := cfg.pollInterval()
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

	started := time.Now()
	var failureClock behavior.ProvisionalFailure
	for {
		done, err := probe(ctx)
		var provisional provisionalFailure
		var forbidden forbiddenAtDeadline
		switch {
		case errors.As(err, &provisional):
			if held := failureClock.Age(true, provisional.since); held >= cfg.ProvisionalFailureWindow {
				return fmt.Errorf("%w, and stayed that way for %s", provisional.err, held.Round(time.Second))
			}
		case errors.As(err, &forbidden):
			return err
		case err != nil && ctx.Err() != nil:
			return cfg.stopped(ctx, what, started)
		case retryCreatePoll(ctx, err):
			// With no new state to evaluate, keep polling within the same deadline.
		case err != nil:
			return err
		default:
			failureClock = behavior.ProvisionalFailure{}
		}
		if done {
			return nil
		}

		if sleepOrCancel(ctx, interval) != nil {
			return cfg.stopped(ctx, what, started)
		}
	}
}

func (c waitConfig) stopped(ctx context.Context, what string, started time.Time) stoppedWaiting {
	raise := c.Raise
	if raise == "" {
		raise = "the resource's `timeouts` block, or `operation_timeout` in the provider block"
	}
	return stoppedWaiting{
		what: what, waited: time.Since(started), raise: raise,
		interrupted: !errors.Is(ctx.Err(), context.DeadlineExceeded),
	}
}

func unknownStateError(what, state string) error {
	return fmt.Errorf(
		"the platform reports the %s as %q, which this provider does not recognise. "+
			"Either the landscape is running a newer API than this provider was built "+
			"against, or the value is a typo upstream. Check the resource in the console",
		what, state)
}

func withTimeout(ctx context.Context, get func(context.Context, time.Duration) (time.Duration, diag.Diagnostics), fallback time.Duration, diags *diag.Diagnostics) (context.Context, context.CancelFunc) {
	return context.WithTimeout(withRun(ctx), configuredTimeout(ctx, get, fallback, diags))
}

// configuredTimeout is also used when an operation saves the duration for a later retry.
func configuredTimeout(ctx context.Context, get func(context.Context, time.Duration) (time.Duration, diag.Diagnostics), fallback time.Duration, diags *diag.Diagnostics) time.Duration {
	d, ds := get(ctx, fallback)
	diags.Append(ds...)
	if d <= 0 {
		return fallback
	}
	return d
}

// undatedFailureReads is the time a wait for the whole recovery window has for
// its reads and for the reads that decide the create's outcome after it.
const undatedFailureReads = 30 * time.Second

// undatedFailurePoll caps `poll_interval` in that wait, so that a read lands
// between the end of the window and the end of the wait.
const undatedFailurePoll = undatedFailureReads / 2

// wholeWindowLimit is the most that a takeover waits after `timeouts.create`.
func wholeWindowLimit(window time.Duration) time.Duration { return window + undatedFailureReads }

// wholeWindowTimeout is a `timeouts.create` that lasts for the whole window
// from an apply's first read, whatever `poll_interval` is.
func wholeWindowTimeout(cfg waitConfig) time.Duration {
	return (wholeWindowLimit(cfg.ProvisionalFailureWindow) + cfg.pollInterval() + time.Second - 1).Truncate(time.Second)
}

func backoffCeiling(cfg waitConfig, n int, most time.Duration) time.Duration {
	return doubledUpTo(cfg.pollInterval(), n, most)
}
