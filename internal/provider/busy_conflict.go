package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var busyReasons = map[string][]string{
	operationCreateVPCPeering: {conflictInUse},
	"setVPCSecurityGroups":    {conflictInUse},
	operationCreateSubnet:     {conflictInUse},
	"updateSecurityGroup":     {conflictInUse},
	"createSecurityGroup":     {"CONFLICT_DUPLICATE"},
	// Quota causes answer CONFLICT_STATE.
	"updateFileStore": {conflictInUse, conflictState},
}

type dependency struct {
	name  string
	state func(ctx context.Context) (state string, ok bool, err error)
	busy  []string
}

func dependsOn[T any](name string, read stateRead[T], state func(T) (string, bool), busy ...string) dependency {
	return dependency{
		name: name,
		busy: busy,
		state: func(ctx context.Context) (string, bool, error) {
			body, _, _, err := read(ctx)
			if err != nil || body == nil {
				return "", false, err
			}
			s, ok := state(*body)
			return s, ok, nil
		},
	}
}

type busyRetry struct {
	operation string
	reasons   []string
	cfg       waitConfig
	deps      []dependency

	backoffCap time.Duration
	jitter     func(time.Duration) time.Duration
	sleep      func(context.Context, time.Duration) error

	resentSettled bool

	refusals int
}

func newBusyRetry(operation string, cfg waitConfig, deps ...dependency) *busyRetry {
	reasons, ok := busyReasons[operation]
	if !ok {
		panic(fmt.Sprintf("%s is not decided as waiting out an unsettled 409", operation))
	}
	return &busyRetry{
		operation:  operation,
		reasons:    reasons,
		cfg:        cfg,
		deps:       deps,
		backoffCap: time.Minute,
		jitter:     fullJitter,
		sleep:      sleepOrCancel,
	}
}

func (b *busyRetry) afterConflict(ctx context.Context, resp *http.Response, body []byte) (bool, error) {
	if b == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		return false, nil
	}
	var refusal *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(resp, body), &refusal) || !slices.ContainsFunc(b.reasons, refusal.HasReason) {
		return false, nil
	}

	dep, state, found, settledDep := b.busyDependency(ctx)
	if !found {
		return b.resendOnceSettled(ctx, settledDep, resp, body)
	}

	b.refusals++
	if b.refusals > 1 {
		if err := b.sleep(ctx, b.jitter(b.backoff(b.refusals-2))); err != nil {
			return false, fmt.Errorf("%s kept refusing while %s was mid-change, and the wait "+
				"before sending again ended: %w", b.operation, dep.name, err)
		}
	}

	tflog.Info(ctx, "the platform refused the write while something it depends on is mid-change, "+
		"so it's sent again once that settles", withRequestID(map[string]any{
		nameOperation: b.operation,
		"waiting":     dep.name,
		nameState:     state,
		"refusals":    b.refusals,
	}, resp, body))
	if err := b.awaitLeaving(ctx, dep); err != nil {
		return false, fmt.Errorf("%s read %q, so this apply waited for it to settle before sending "+
			"%s again, and the wait ended: %w", dep.name, state, b.operation, err)
	}
	return true, nil
}

func (b *busyRetry) resendOnceSettled(ctx context.Context, dep *dependency, resp *http.Response, body []byte) (bool, error) {
	if dep == nil || !slices.Contains(b.reasons, conflictInUse) || b.resentSettled {
		return false, nil
	}
	b.resentSettled = true
	if err := b.sleep(ctx, b.jitter(b.backoff(0))); err != nil {
		return false, fmt.Errorf("%s refused while %s read %q, and the wait before sending once "+
			"more ended: %w", b.operation, dep.name, settledState, err)
	}
	tflog.Info(ctx, "the platform refused the write, and what it depends on already reads settled, "+
		"so it's sent once more", withRequestID(map[string]any{
		nameOperation: b.operation,
		"dependency":  dep.name,
	}, resp, body))
	return true, nil
}

const settledState = "active"

func onlyReasons(e *k0rdent.APIError, allowed ...string) bool {
	for _, r := range append([]string{e.Reason}, e.DetailReasons()...) {
		if r != "" && !slices.Contains(allowed, r) {
			return false
		}
	}
	return true
}

func (b *busyRetry) busyDependency(ctx context.Context) (dep dependency, state string, found bool, settled *dependency) {
	for _, dep := range b.deps {
		state, ok, err := dep.state(ctx)
		if err != nil {
			tflog.Debug(ctx, "could not read what a refused write depends on, so the refusal stands",
				map[string]any{nameOperation: b.operation, "dependency": dep.name, nameError: redactDiagnosticText(err.Error())})
			continue
		}
		if ok && slices.Contains(dep.busy, state) {
			return dep, state, true, nil
		}
		if ok && state == settledState && settled == nil {
			settled = &dep
		}
	}
	return dependency{}, "", false, settled
}

func (b *busyRetry) awaitLeaving(ctx context.Context, dep dependency) error {
	return waitFor(ctx, b.cfg, dep.name+" to settle", func(ctx context.Context) (bool, error) {
		state, ok, err := dep.state(ctx)
		if err != nil {
			return false, err
		}
		return !ok || !slices.Contains(dep.busy, state), nil
	})
}

func (b *busyRetry) backoff(n int) time.Duration {
	return backoffCeiling(b.cfg, n, b.backoffCap)
}

func (r route) path(values map[string]string) string {
	out := make([]string, len(r))
	for i, seg := range r {
		if name, isParam := strings.CutPrefix(seg, "{"); isParam {
			seg = url.PathEscape(values[strings.TrimSuffix(name, "}")])
		}
		out[i] = seg
	}
	return "/" + strings.Join(out, "/")
}

func (b *busyRetry) sendUntilSettled(ctx context.Context, send func(context.Context) (*http.Response, []byte, error)) error {
	for {
		resp, body, err := send(ctx)
		if err == nil {
			again, waitErr := b.afterConflict(ctx, resp, body)
			if waitErr != nil {
				return waitErr
			}
			if again {
				continue
			}
		}
		return nil
	}
}

func (b *busyRetry) report(diags *diag.Diagnostics, what apiCall, resp *http.Response, body []byte, waitErr error) {
	var refused diag.Diagnostics
	addAPIError(&refused, what, resp, body, nil)
	for _, d := range refused.Errors() {
		diags.AddError(d.Summary(), d.Detail()+"\n\n"+redactDiagnosticText(waitErr.Error()+requestIDLine(requestIDIn(waitErr))))
	}
}
