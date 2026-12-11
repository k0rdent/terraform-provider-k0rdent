package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// waitConfig bounds one lifecycle wait.
type waitConfig struct {
	Timeout time.Duration
	// Long is the default for a cluster's and an instance group's create and
	// delete, which take hours on hardware. Zero means Timeout.
	Long     time.Duration
	Interval time.Duration
	// ProvisionalFailureWindow is how long a provisionalFailure is tolerated.
	// Zero means terminal on sight.
	ProvisionalFailureWindow time.Duration
	// LeftoverWindow is how long a project's destroy waits for the platform
	// to remove its own objects whose owner is gone before it warns about
	// them. Zero means warn on sight. See awaitLeftovers.
	LeftoverWindow time.Duration
	// Raise names the settings that lengthen this wait, for the timeout message.
	// Empty means the resource's `timeouts` block and `operation_timeout`.
	Raise string
}

// long is the default for a create or delete that builds or frees hardware.
func (c waitConfig) long() time.Duration {
	if c.Long > 0 {
		return c.Long
	}
	return c.Timeout
}

// provisionalFailure marks a failure the API says a poller must not stop on.
// waitFor tolerates it for ProvisionalFailureWindow and then reports it.
//
// The contract's ClusterState: `failed` "is not a stop condition for a poller:
// a watchdog-force-failed cluster may still return to `active` with no user
// action". Failing on sight taints a cluster that was about to come good, and
// treating it as pending burns the whole timeout. Clusters, and a network
// straight after its delete is accepted, read it. KubeconfigStatus calls
// `failed` terminal outright.
type provisionalFailure struct {
	err error
	// since is when the platform says the failure happened, on the runner's
	// clock, zero when it doesn't. The window counts from it, so a later run
	// reading the same failure past the window reports it at once.
	since time.Time
}

func (p provisionalFailure) Error() string { return p.err.Error() }
func (p provisionalFailure) Unwrap() error { return p.err }

// errWaitTimeout is returned when a wait stops before the operation settles,
// because its timeout ran out or the run was interrupted. It is a sentinel so
// callers can say "still in progress" rather than "failed".
var errWaitTimeout = errors.New("timed out waiting for the operation to settle")

// errWaitInterrupted is the part of errWaitTimeout an interrupt caused rather
// than a timeout. Terraform cancels the provider's context on Ctrl-C.
var errWaitInterrupted = errors.New("interrupted while waiting for the operation to settle")

// stoppedWaiting is the error a wait returns when it stops before the
// operation settles: errWaitTimeout, and errWaitInterrupted too when the run
// was interrupted. It says how far the object had got, so the user knows what
// is still running.
type stoppedWaiting struct {
	// what follows "for", as in "the cluster to finish creating".
	what   string
	waited time.Duration
	// interrupted is true when the context was cancelled rather than timed out.
	interrupted bool
	// last is the state the last read reported, empty when none was read.
	last string
	// raise names the settings that lengthen the wait.
	raise string
	// failing is the failure the last read reported when the platform can
	// still take it back. Nil otherwise.
	failing error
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

// stillRunning reports a wait that stopped while the operation was still
// going, rather than one that failed.
func stillRunning(err error) bool { return errors.Is(err, errWaitTimeout) }

// waitInterrupted reports a wait the run's interrupt stopped.
func waitInterrupted(err error) bool { return errors.Is(err, errWaitInterrupted) }

// withLastState puts the state a wait last read on a stoppedWaiting error, and
// returns any other error as it is.
func withLastState(err error, last string) error {
	var stopped stoppedWaiting
	if last == "" || !errors.As(err, &stopped) || stopped.last != "" {
		return err
	}
	stopped.last = last
	return stopped
}

// withFailure puts the last read's failure on a stoppedWaiting error, and
// returns any other error, or a nil failing, as it is.
func withFailure(err, failing error) error {
	var stopped stoppedWaiting
	if failing == nil || !errors.As(err, &stopped) {
		return err
	}
	stopped.failing = failing
	return stopped
}

// failedWhenStopped reports a wait that stopped while the object read as
// failed: still errWaitTimeout, but the platform named the failure, so a
// caller reports it as the failure rather than as still running.
func failedWhenStopped(err error) bool {
	var stopped stoppedWaiting
	return errors.As(err, &stopped) && stopped.failing != nil
}

// waitFor polls probe until it reports done, the context is cancelled, or the
// timeout expires.
//
// The API is asynchronous: `createCluster` answers `201` with `state: creating`
// and `scaleCluster` answers `200` while the node count is still the old one,
// while Terraform's contract is that a resource is usable once `apply` returns.
// Waiting lives here rather than in the client because the layer that knows
// which lifecycle transition it is in is the one that knows what settled
// means, and because a client waiter would collapse a `404` to a nil result,
// which in Terraform is the difference between no change and destroy and
// recreate.
//
// A probe that returns an error ends the wait, so nothing is retried here. A
// rejected mint spends one of ten per minute, a revoked credential answers the
// same `401` as an expired one, and a `409` during a lifecycle change means
// something real. Telling those apart is not a loop's job.
//
// A wait that stops early returns stoppedWaiting, a provisionalFailure still
// inside its window included: the contract says the platform may yet recover
// from one.
func waitFor(ctx context.Context, cfg waitConfig, what string, probe func(context.Context) (bool, error)) error {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	// The caller may already have bounded the context from the resource's own
	// `timeouts` block. Bounding it again with the provider default would cap
	// that, so raising a per-resource timeout above `operation_timeout` would
	// do nothing.
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultOperationTimeout
	}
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
		// Probe before sleeping, so a fast operation doesn't pay a poll
		// interval to notice it already finished.
		done, err := probe(ctx)
		var provisional provisionalFailure
		switch {
		case errors.As(err, &provisional):
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if !provisional.since.IsZero() && provisional.since.Before(failingSince) {
				failingSince = provisional.since
			}
			if held := time.Since(failingSince); held >= cfg.ProvisionalFailureWindow {
				return fmt.Errorf("%w, and stayed that way for %s",
					provisional.err, held.Round(time.Second))
			}
		case err != nil && ctx.Err() != nil:
			// The deadline or an interrupt landed during a read, which stops
			// the wait. It isn't a failed read.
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

// unknownStateError reports a state the contract does not define. The provider
// cannot tell progress from a dead end, so it stops now and names the value
// rather than burning the full timeout on a draft API.
func unknownStateError(what, state string) error {
	return fmt.Errorf(
		"the platform reports the %s as %q, which this provider does not recognise. "+
			"Either the landscape is running a newer API than this provider was built "+
			"against, or the value is a typo upstream. Check the resource in the console",
		what, state)
}
