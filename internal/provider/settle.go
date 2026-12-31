package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type verdict int

const (
	// The zero value, so a state a table leaves out stops the wait.
	unrecognised verdict = iota
	keepWaiting
	settled
	settledOnceReady
	failsProvisionally
	failsTerminally
)

const (
	reportsAs   = "the platform reports %s as %s"
	afterDelete = "the platform reports %s as %q after the delete was accepted"
	failedState = "failed"
)

type stateRule struct {
	verdict verdict
	says    string
	detail  bool
}

type stateTable struct {
	missing stateRule
	states  map[string]stateRule
}

type stateKind[T any] struct {
	name        string
	subject     string
	state       func(T) (string, bool)
	detail      func(T) string
	uid         func(T) string
	reason      func(T) string
	ready       func(T) (bool, error)
	final       func(T) bool
	failedSince func(T) time.Time

	settle stateTable
	delete stateTable

	deleting string

	busy []string

	// waitsOutRefusals sends a settled object's delete again while refusalClears.
	waitsOutRefusals bool

	released []string

	resource string
	long     bool
}

func (k stateKind[T]) timeout(cfg waitConfig) time.Duration {
	if k.long {
		return cfg.long()
	}
	return cfg.Timeout
}

type stateRead[T any] func(context.Context) (body *T, resp *http.Response, raw []byte, err error)

func (k stateKind[T]) decide(table stateTable, body T) (verdict, error) {
	state, reported := k.state(body)
	rule := table.missing
	if reported {
		rule = table.states[state]
	}

	switch rule.verdict {
	case settled, keepWaiting:
		return rule.verdict, nil
	case settledOnceReady:
		ready, err := k.ready(body)
		switch {
		case err != nil:
			return failsTerminally, err
		case ready:
			return settled, nil
		default:
			return keepWaiting, nil
		}
	case failsProvisionally, failsTerminally:
		return k.refusal(rule, state, body)
	default:
		return unrecognised, unknownStateError(k.name, state)
	}
}

func (k stateKind[T]) refusal(rule stateRule, state string, body T) (verdict, error) {
	v := rule.verdict
	if v == failsProvisionally && k.final != nil && k.final(body) {
		v = failsTerminally
	}
	subject := k.subject
	if subject == "" {
		subject = "the " + k.name
	}
	says := rule.says
	if says == "" {
		says = reportsAs
	}
	msg := fmt.Sprintf(says, subject, state)
	if rule.detail && k.detail != nil {
		msg += k.detail(body)
	}
	if state == stateDeleting || state == deletedState {
		return v, teardownRefusal{state, platformRefusal{msg}}
	}
	return v, platformRefusal{msg}
}

type teardownRefusal struct {
	state string
	platformRefusal
}

func (e teardownRefusal) Unwrap() error { return e.platformRefusal }

type platformRefusal struct{ msg string }

func (p platformRefusal) Error() string { return p.msg }

func refusedByPlatform(err error) bool {
	var r platformRefusal
	return errors.As(err, &r)
}

func (k stateKind[T]) awaitSettled(ctx context.Context, cfg waitConfig, what string, read stateRead[T]) error {
	_, err := k.awaitObservation(ctx, cfg, what, read)
	return err
}

// Return the observation that completed the wait. The next read can
// already describe a different operation on the same object.
func (k stateKind[T]) awaitObservation(ctx context.Context, cfg waitConfig, what string, read stateRead[T]) (*T, error) {
	var observation *T
	var last string
	var failing error
	err := waitFor(ctx, cfg, what, func(ctx context.Context) (bool, error) {
		body, resp, raw, err := read(ctx)
		if err != nil {
			return false, err
		}
		if body == nil {
			return false, fmt.Errorf("reading the %s while waiting: %w", k.name,
				k0rdent.CheckResponse(resp, raw))
		}
		observation = body
		last, _ = k.state(*body)
		result, failure := k.decide(k.settle, *body)
		if failure != nil && last == failedState && k.reason != nil {
			failure = withCapacityRecovery(failure, k.resource, k.reason(*body), resp)
		}
		done, err := probeVerdict(result, failure)
		failing, err = k.provisionalEvidence(*body, resp, err)
		return done, err
	})
	return observation, withFailure(withLastState(withAnswered(err, observation != nil), last), failing)
}

// failureIn is the failure body shows, if any, as a read of it during a wait
// would report it: the lifecycle state, and the platform's failure whether
// the state's table calls it provisional or final.
func (k stateKind[T]) failureIn(body T) answerFailure {
	last, _ := k.state(body)
	_, failure := k.decide(k.settle, body)
	if !refusedByPlatform(failure) {
		return answerFailure{}
	}
	if last == failedState && k.reason != nil {
		failure = withCapacityRecovery(failure, k.resource, k.reason(body), nil)
	}
	return answerFailure{last: last, failing: failure}
}

func (k stateKind[T]) provisionalEvidence(body T, resp *http.Response, err error) (error, error) {
	var provisional provisionalFailure
	if !errors.As(err, &provisional) {
		return nil, err
	}
	if k.failedSince == nil {
		return provisional.err, err
	}
	provisional.since = behavior.LocalFailureTime(k.failedSince(body), resp)
	return provisional.err, provisional
}

func (k stateKind[T]) stateOf(body *T) (string, bool) {
	if body == nil {
		return "", false
	}
	return k.state(*body)
}

func probeVerdict(v verdict, err error) (bool, error) {
	switch v {
	case settled:
		return true, nil
	case keepWaiting:
		return false, nil
	case failsProvisionally:
		return false, provisionalFailure{err: err}
	default:
		return false, err
	}
}

func stateDetail(message *string, reason string) string {
	var parts []string
	if reason != "" {
		parts = append(parts, "reason "+reason)
	}
	if message != nil && *message != "" {
		parts = append(parts, *message)
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, "; ")
}

func reasonString(r *k0rdent.StateReason) string {
	if r == nil {
		return ""
	}
	return string(*r)
}

func goingAway(state string) bool {
	return state == stateDeleting || state == deletedState
}

// keepableState reports a last observed state in which the object is worth
// keeping. An object nothing has read yet has none.
func keepableState(state string) bool { return state != failedState && !goingAway(state) }

// Subnets and peerings have no updating state. An unexpected state stops the wait.
func networkSettleTable[S ~string](active, creating, deleting, failed S, updating ...S) stateTable {
	states := map[string]stateRule{
		string(active):   {verdict: settled},
		string(creating): {verdict: keepWaiting},
		string(deleting): {verdict: failsTerminally, detail: true, says: createTeardownSays},
		string(failed):   {verdict: failsTerminally, detail: true},
	}
	for _, state := range updating {
		states[string(state)] = stateRule{verdict: keepWaiting}
	}
	return stateTable{missing: stateRule{verdict: settled}, states: states}
}

func networkDeleteTable[S ~string](failure verdict, active, creating, deleting, failed S, updating ...S) stateTable {
	unexpected := stateRule{verdict: failure, says: afterDelete}
	states := map[string]stateRule{
		string(active):   unexpected,
		string(creating): unexpected,
		string(deleting): {verdict: keepWaiting},
		string(failed):   {verdict: failure, detail: true},
	}
	for _, state := range updating {
		states[string(state)] = unexpected
	}
	return stateTable{missing: stateRule{verdict: keepWaiting}, states: states}
}
