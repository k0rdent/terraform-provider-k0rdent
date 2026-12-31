package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// comparison is what the takeover of a kind checks before it sends anything.
type comparison[B any] struct {
	// refuses says why the takeover would refuse the object as it is. It leaves
	// p.open set for what it couldn't compare.
	refuses func(ctx context.Context, p *plannedCreate, at plannedID, got *B) diag.Diagnostics
	// settings contains the values checked by refuses. During deletion the
	// provider lacks the replacement configuration, so it verifies that these
	// values still match the ones accepted at plan time. users includes SSH
	// users in the comparison.
	settings func(ctx context.Context, at plannedID, got *B, users bool) (any, error)
}

// comparing supplies the resource type's takeover checks to the view. While an
// object is changing, its settings may be incomplete. Adoption waits for it to
// settle, so this check skips the comparison.
func comparing[B any](v nameView, states stateKind[B], c comparison[B]) nameView {
	v.settling = func(live createLookup) bool {
		got, isKind := live.object.(*B)
		return !isKind || got == nil || stillSettling(states, *got)
	}
	v.takeover = func(ctx context.Context, p *plannedCreate, at plannedID, live createLookup) (diag.Diagnostics, bool) {
		got, isKind := live.object.(*B)
		if !isKind || v.settling(live) {
			return nil, false
		}
		ds := c.refuses(ctx, p, at, got)
		return ds, ds.HasError() || !p.open
	}
	v.settings = c.settingsDigest
	if states.settle.states != nil {
		v.checkTakeoverState = func(live createLookup) error {
			got, ok := live.object.(*B)
			if ok && got != nil {
				if outcome, err := states.decide(states.settle, *got); outcome == unrecognised {
					return err
				}
			}
			return nil
		}
	}
	return v
}

// settingsDigest identifies the settings that refuses accepted.
func (c comparison[B]) settingsDigest(ctx context.Context, at plannedID, live createLookup, users bool) (string, error) {
	got, isKind := live.object.(*B)
	if !isKind || got == nil {
		return "", errors.New("the read of the object showed no settings")
	}
	values, err := c.settings(ctx, at, got, users)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(values)
	return tokenDigest(string(raw)), err
}

// stillSettling reports an object that a takeover would wait for. A project has
// no such state.
func stillSettling[B any](states stateKind[B], got B) bool {
	return states.settle.states != nil && observedSettlement(states, got).outcome == keepWaiting
}

// liveUsers are SSH users as their comparison sees them. A key that the caller
// can't read stays out, as the plan couldn't have accepted it.
func (r *clusterResource) liveUsers(ctx context.Context, users []k0rdent.SshUser) any {
	type liveUser struct {
		User k0rdent.SshUser
		Keys []string
	}
	out := make([]liveUser, 0, len(users))
	for _, user := range users {
		keys, _, _ := readFingerprints(ctx, r.meta, derefOrNil(user.SshPublicKeyCredentials))
		out = append(out, liveUser{user, keys})
	}
	slices.SortFunc(out, func(a, b liveUser) int { return cmp.Compare(a.User.Username, b.User.Username) })
	return out
}

type poolResizeCounts struct {
	want, have map[string]int64
}

// refusePoolBounds refuses the counts that the takeover would have to change
// and that the object's own ClusterType doesn't allow.
func refusePoolBounds(ctx context.Context, meta *Meta, region, bound string, counts poolResizeCounts, countAttr string, requireBounds bool) diag.Diagnostics {
	changed := map[string]int64{}
	for id, count := range counts.want {
		if now, there := counts.have[id]; !there || now != count {
			changed[id] = count
		}
	}
	if _, version := refTypeAndVersion(bound); version == "" || len(changed) == 0 {
		return nil
	}
	var ds diag.Diagnostics
	source, ok := readPoolCatalog(ctx, meta, types.StringValue(region), types.StringValue(bound))
	if bounds, known := source.bounds(); ok && known {
		bounds.check(changed, countAttr, "", &ds)
	} else if requireBounds {
		detail := "The platform didn't return the bounds of the ClusterType version for this resize. "
		if answer, ok := errors.AsType[*k0rdent.APIError](source.readErr); ok &&
			(answer.StatusCode == http.StatusUnauthorized || answer.StatusCode == http.StatusForbidden) {
			detail += "Check that the provider's credential can read that ClusterType version. "
		}
		ds.AddError("Could not check the node pool bounds", detail+
			"Plan and apply again once the catalog returns the node pool bounds. "+
			"To apply other edits while the bounds are unavailable, restore the previous pool counts. "+
			"You can still run `terraform destroy`.")
	}
	return ds
}
