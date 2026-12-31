package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	reasonInsufficientCapacity = "INSUFFICIENT_CAPACITY"

	freedPause = 2 * time.Second
	freedMost  = 10 * time.Second
)

// freedRetry sends a create again that was refused for room which this run's
// own delete is about to give back.
type freedRetry struct {
	ledger *freedLedger
	target clusterTarget
	// hosted is set for a kind the platform places on a shared control plane
	// host, and refuses while no host has room.
	hosted bool
	sleep  func(context.Context, time.Duration) error

	refusals int // waited for
	resends  int // waits that ran to their end
	first    time.Time
	reason   string
}

func newFreedRetry(meta *Meta, target clusterTarget, hosted bool) *freedRetry {
	return &freedRetry{ledger: &meta.freed, target: target, hosted: hosted, sleep: sleepOrCancel}
}

// after reports whether to send the create again. The contract says that
// neither refusal writes anything, so the earlier create can't still land.
func (f *freedRetry) after(ctx context.Context, resp *http.Response, body []byte) (bool, error) {
	left, reason := f.owed(resp, body)
	if left <= 0 {
		return false, nil
	}
	if f.refusals == 0 {
		f.first = time.Now()
	}
	pause := min(doubledUpTo(freedPause, f.refusals, freedMost), left)
	f.refusals++
	f.reason = reason
	tflog.Info(ctx, "the platform refused the create for room that a delete of this run is giving back, so it's sent again",
		withRequestID(map[string]any{nameReason: reason, "refusals": f.refusals, "pause": pause.String()}, resp, body))
	if err := f.sleep(ctx, pause); err != nil {
		return false, fmt.Errorf("the wait for the deleted object's room ended: %w", err)
	}
	f.resends++
	return true, nil
}

// owed returns how much longer a delete of this run can still give back the
// room that the create was refused for, zero or less if none can.
func (f *freedRetry) owed(resp *http.Response, body []byte) (left time.Duration, reason string) {
	if f == nil || resp == nil {
		return 0, ""
	}
	var refusal *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(resp, body), &refusal) {
		return 0, ""
	}
	until, reason := f.until(resp.StatusCode, refusal)
	return time.Until(until), reason
}

// lookedMeanwhile counts a refusal whose wait was spent looking for an earlier
// create.
func (f *freedRetry) lookedMeanwhile(reason string, refused time.Time) {
	if f.refusals == 0 {
		f.first = refused
	}
	f.refusals++
	f.resends++
	f.reason = reason
}

// until returns when to stop sending the create again, the zero time if no
// delete of this run can make it fit.
func (f *freedRetry) until(status int, refusal *k0rdent.APIError) (until time.Time, reason string) {
	recent := f.ledger.recent()
	switch {
	case status == http.StatusConflict && refusal.HasReason(reasonQuotaExceeded):
		reason = reasonQuotaExceeded
		for _, q := range quotaRefusals(refusal) {
			if !f.canFit(q, recent) {
				return time.Time{}, reason
			}
		}
	case status == http.StatusUnprocessableEntity && f.hosted && refusal.HasReason(reasonInsufficientCapacity):
		reason = reasonInsufficientCapacity
		recent = f.clustersHere(recent)
	default:
		return time.Time{}, ""
	}
	for _, d := range recent {
		if end := d.at.Add(freedWindow); end.After(until) {
			until = end
		}
	}
	return until, reason
}

func (f *freedRetry) clustersHere(recent []freedCapacity) (here []freedCapacity) {
	for _, d := range recent {
		if d.kind == nameCluster && d.region == f.target.region {
			here = append(here, d)
		}
	}
	return here
}

// canFit reports whether the refused amount fits every scope once this run's
// deletes are counted out of it. A quota that others use up doesn't change by
// waiting.
func (f *freedRetry) canFit(q quotaRefusal, recent []freedCapacity) bool {
	freed := func(scope string) (sum int64) {
		for _, d := range recent {
			if scope != "project" || d.project == f.target.project {
				sum += d.amounts[q.Dimension]
			}
		}
		return sum
	}
	if len(q.Scopes) == 0 {
		return q.Requested <= q.Admissible+freed(q.BindingScope)
	}
	for _, s := range q.Scopes {
		if q.Requested > s.Limit || q.Requested > s.Limit-s.Used+freed(s.Scope) {
			return false
		}
	}
	return true
}

// report tells the user about the wait, which Terraform shows only once the
// create ends.
func (f *freedRetry) report(diags *diag.Diagnostics, kind string, created bool) {
	if f == nil || f.refusals == 0 {
		return
	}
	why := fmt.Sprintf("This apply had deleted an object that used the same quota or servers. The platform "+
		"refused to create the %s with %s. The rejected request didn't create a resource", kind, f.reason)
	if f.resends == 0 {
		*diags = explained(*diags, why+". This apply stopped before retrying the create.")
		return
	}
	why += fmt.Sprintf(". This apply sent the create again over %s, %d time(s).", time.Since(f.first).Round(time.Second), f.resends)
	if created {
		diags.AddWarning(fmt.Sprintf("The %s create succeeded after waiting for capacity", kind),
			why+" The platform accepted the retried request. There is nothing to do.")
		return
	}
	*diags = explained(*diags, why+" The error above describes the last request.")
}
