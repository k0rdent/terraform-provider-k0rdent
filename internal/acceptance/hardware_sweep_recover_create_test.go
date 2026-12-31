package acceptance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func (r *sweepRun) recoverSweepCreates(ctx context.Context) error {
	endpoint := hardwareSweepList(r.meta.Endpoint)
	known := make(map[realapi.SweepObject]bool, len(r.allMade))
	for o := range r.allMade {
		o.UID = ""
		known[o] = true
	}
	var errs []error
	for _, proof := range r.proofs {
		found, err := r.recoverSweepCreate(ctx, proof, known[proof.Object])
		errs = append(errs, err)
		if found {
			known[proof.Object] = true
		}
	}
	if len(r.proofs) != 0 {
		list, err := realapi.ReadHardwareSweep(endpoint.Path, endpoint.Run, endpoint.Endpoint)
		if err != nil {
			errs = append(errs, err)
		} else {
			r.damaged = list.Damaged
		}
	}
	return errors.Join(errs...)
}

func (r *sweepRun) recoverSweepCreate(ctx context.Context, proof realapi.SweepCreateProof, known bool) (bool, error) {
	o := proof.Object
	if !sweepScopeMatchesAPI(o) || r.wasBefore(o) {
		return false, nil
	}
	var found bool
	err := r.until(ctx, fmt.Sprintf("read %s %q after a lost create", o.Kind, o.ID), func(ctx context.Context) (bool, error) {
		code, view, err := r.readExactSweepObject(ctx, o, sendOnce)
		switch {
		case err != nil || retrySweepRequest(code):
			return false, sweepProblem(o, "GET", code, err)
		case code == http.StatusNotFound:
			return true, nil
		case code != http.StatusOK:
			return true, sweepProblem(o, "GET", code, nil)
		}
		found, err = r.keepRecoveredSweepUID(proof, view, known)
		return true, err
	})
	return found, err
}

func (r *sweepRun) keepRecoveredSweepUID(proof realapi.SweepCreateProof, view sweepView, known bool) (bool, error) {
	o := proof.Object
	token, tagged := view.Tags[createTokenKey].(string)
	if view.ID != o.ID || !tagged || !proof.Matches(token) {
		return false, nil
	}
	uid, valid := view.UID.(string)
	o.UID = strings.ToLower(uid)
	if !valid || !realapi.ValidSweepUID(o.UID) {
		return false, fmt.Errorf("the API returned no valid UID for %s %q after a lost create", o.Kind, o.ID)
	}
	// A pending receipt proves this attempt independently of older UIDs at the address.
	if r.wasBefore(o) || known && !proof.HasReceipt() && !r.allMade[o] {
		return false, nil
	}
	if err := realapi.RecordRecoveredSweepUID(hardwareSweepList(r.meta.Endpoint), proof, o); err != nil {
		return false, fmt.Errorf("record the recovered UID for %s %q: %w", o.Kind, o.ID, err)
	}
	r.allMade[o] = true
	if o.Region == "" || slices.Contains(strings.Split(r.region, ","), o.Region) {
		r.made[o] = true
	}
	return true, nil
}
