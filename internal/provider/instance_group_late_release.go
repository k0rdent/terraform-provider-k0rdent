package provider

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// lateReleaseWindow is how long a release without an answer counts as still on
// its way. A release carries no size to compare, so the platform carries out a
// late one whenever the group is active and still has its hosts. The compute
// service reads a request for at most 15 seconds and answers it within 45. The
// rest is room for the gateways in front of it.
const lateReleaseWindow = 15 * time.Minute

// unansweredRelease is one release request that got no answer.
type unansweredRelease struct {
	Hosts map[string]string `json:"hosts"` // the pool of each instance ID
	At    time.Time         `json:"at"`
}

var unansweredReleasesKey = privateKey[[]unansweredRelease]{"unanswered_releases", "the releases without an answer"}

// loadUnansweredReleases returns the releases that can still arrive.
func loadUnansweredReleases(ctx context.Context, private privateState) []unansweredRelease {
	saved, _ := unansweredReleasesKey.get(ctx, private)
	return slices.DeleteFunc(saved, func(r unansweredRelease) bool { return !time.Now().Before(r.expires()) })
}

// recordUnansweredRelease adds the release to those that can still arrive.
func recordUnansweredRelease(ctx context.Context, private interface {
	privateState
	privateWriter
}, release releasedHosts,
) diag.Diagnostics {
	saved := append(loadUnansweredReleases(ctx, private), unansweredRelease{Hosts: release.pools(), At: time.Now().UTC()})
	return unansweredReleasesKey.set(ctx, private, saved)
}

// competesWith reports whether both requests could be carried out and take
// hosts from the same pool. The platform refuses a whole request if one of its
// hosts has left the group, so two requests that share a host can't both run.
func (r unansweredRelease) competesWith(release releasedHosts) bool {
	samePool := false
	for id, host := range release {
		if _, shared := r.Hosts[id]; shared {
			return false
		}
		samePool = samePool || slices.Contains(slices.Collect(maps.Values(r.Hosts)), host.pool)
	}
	return samePool
}

// expires returns when the release no longer counts as on its way.
func (r unansweredRelease) expires() time.Time {
	return r.At.Add(lateReleaseWindow).Truncate(time.Second).Add(time.Second)
}

// outcome says what the platform can still do with the release.
func (r unansweredRelease) outcome() string {
	return fmt.Sprintf("didn't answer an earlier request to release instances %s, and it can still carry it out until %s",
		quoteEach(sortedKeys(r.Hosts)), r.expires().Format(time.RFC3339))
}

// lateCompetitor returns an earlier release that can still arrive and remove
// other hosts from the same pool, or nil.
func (g heldGroup) lateCompetitor(ctx context.Context, group *instancegroup.Group, earlier []unansweredRelease, release releasedHosts) (*unansweredRelease, error) {
	for _, late := range earlier {
		if !time.Now().Before(late.expires()) || !late.competesWith(release) {
			continue
		}
		present, err := g.presentHosts(ctx, group, late.Hosts)
		if err != nil {
			return nil, err
		}
		if len(present) == len(late.Hosts) {
			return &late, nil
		}
	}
	return nil, nil
}

// awaitLateReleases waits until each competing release was carried out or can
// no longer arrive. It returns the group as it is after that.
func (g heldGroup) awaitLateReleases(ctx context.Context, earlier []unansweredRelease, release releasedHosts) (*instancegroup.Group, error) {
	var late *unansweredRelease
	err := waitFor(ctx, g.r.meta.Wait, "the outcome of an earlier release", func(ctx context.Context) (bool, error) {
		group, err := g.settledGroup(ctx, nil)
		if err != nil {
			return false, err
		}
		found, err := g.lateCompetitor(ctx, group, earlier, release)
		if err != nil {
			return false, err
		}
		if found != nil && late == nil {
			// Terraform shows the plan's warning only at the end of an
			// `apply -auto-approve`, so the log is the one place that explains the wait.
			tflog.Warn(ctx, "waiting before a release, because the platform "+found.outcome(), map[string]any{nameInstanceGroup: g.held.id})
		}
		late = cmp.Or(found, late)
		return found == nil, nil
	})
	if err != nil && late != nil {
		return nil, fmt.Errorf("the platform %s. Releasing %s as well could leave fewer hosts than `node_pool` asks for, so the provider didn't send it: %w",
			late.outcome(), quoteEach(sortedKeys(release)), err)
	}
	if err != nil {
		return nil, err
	}
	// The last release can land between the two reads above.
	return g.settledGroup(ctx, nil)
}
