package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func groupIs(group *instancegroup.Group, state k0rdent.InstanceGroupState) bool {
	return group != nil && group.State != nil && *group.State == state
}

func groupPool(group *instancegroup.Group, id string) (instancegroup.NodePool, bool) {
	for _, pool := range group.NodePools {
		if pool.NodePool == id {
			return pool, true
		}
	}
	return instancegroup.NodePool{}, false
}

// heldHosts is the number of hosts a pool holds. A pool created at zero has no
// reservation, so the platform never reports counts for it.
func heldHosts(pool instancegroup.NodePool) (int64, bool) {
	held, known := pool.HeldCount()
	return held, known || pool.DesiredCount == 0
}

// heldOrDesired takes the desired size for a pool whose count wasn't reported.
func heldOrDesired(pool instancegroup.NodePool) int64 {
	if held, known := heldHosts(pool); known {
		return held
	}
	return pool.DesiredCount
}

var errGroupCountsMissing = errors.New("the platform didn't report how many hosts the instance group's pools hold")

// checkSettled refuses another group under the held ID, and an active group
// whose answer leaves out the hosts that the named pools hold. The platform
// omits the live counts when it can't read them.
func (g heldGroup) checkSettled(group *instancegroup.Group, pools map[string]int64) error {
	if group.Id != g.held.id {
		return fmt.Errorf("the platform answered with instance group %q", group.Id)
	}
	if moved := g.held.check(instanceGroupKind, uidOf(group.Uid)); moved != nil {
		return fmt.Errorf("the instance group changed identity: %w", moved)
	}
	if !groupIs(group, k0rdent.InstanceGroupStateActive) {
		return nil
	}
	for id := range pools {
		if pool, ok := groupPool(group, id); ok {
			if _, known := heldHosts(pool); !known {
				return provisionalFailure{err: errGroupCountsMissing}
			}
		}
	}
	return nil
}

// settledGroup waits until no operation runs on the held group.
func (g heldGroup) settledGroup(ctx context.Context, pools map[string]int64) (*instancegroup.Group, error) {
	return g.r.waitForSettled(ctx, g.target, g.held.id, func(group *instancegroup.Group) error {
		return g.checkSettled(group, pools)
	})
}

func lastFailure(group *instancegroup.Group) string {
	if reason := reasonString(group.StateReason); reason != "" {
		return fmt.Sprintf(". The group's last operation failed with `%s`: %s", reason, deref(group.StateMessage))
	}
	return ""
}

// readGroupForScale returns a nil group and nil error only for a missing group.
func (r *instanceGroupResource) readGroupForScale(ctx context.Context, target clusterTarget, id string) (*instancegroup.Group, error) {
	group, resp, raw, err := r.reader(target, id)(ctx)
	switch {
	case err != nil && ctx.Err() == nil && gatewayOrDrop(nil, err):
		return nil, provisionalFailure{err: err}
	case err != nil:
		return nil, err
	case group != nil:
		return group, nil
	case isNotFound(resp, raw):
		return nil, nil
	case resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || gatewayOrDrop(resp, nil)):
		return nil, provisionalFailure{err: k0rdent.CheckResponse(resp, raw)}
	default:
		if refused := k0rdent.CheckResponse(resp, raw); refused != nil {
			return nil, refused
		}
		return nil, answeredWithout(resp, instanceGroupKind)
	}
}

// surplusAdvice gives recovery steps for a pool with more
// hosts than configured.
func surplusAdvice(held int64) string {
	return fmt.Sprintf("To release the extra hosts, deprovision them and name exactly those in `release_instances`. "+
		"To keep them, or if the platform can't release them yet, set the pool's size to %d and remove their names.", held)
}

// unsettledPoolAdvice gives recovery steps when a plan can't reach the
// configured pool size. A shortfall requires a new plan that
// reads the group again.
func unsettledPoolAdvice(held, size int64) string {
	if held < size {
		return "To grow the pool, run `terraform apply` again, without `-refresh=false`."
	}
	return "Plan again. " + surplusAdvice(held)
}

// warnSurplusHosts reports managed pools that hold more hosts than they ask
// for. State holds the smaller number, so the plan alone wouldn't show it.
func warnSurplusHosts(group *instancegroup.Group, managed map[string]attr.Value, diags *diag.Diagnostics) {
	if group == nil {
		return
	}
	for _, pool := range group.PoolSizeMismatches() {
		if _, ok := managed[pool.Pool]; !ok || pool.Held <= pool.Desired {
			continue
		}
		diags.AddAttributeWarning(path.Root(nameNodePool).AtMapKey(pool.Pool),
			fmt.Sprintf("Pool %q holds more hosts than it asks for", pool.Pool),
			redactDiagnosticText(fmt.Sprintf("It holds %d hosts and asks for %d. A release is still finishing, or it failed%s. %s",
				pool.Held, pool.Desired, lastFailure(group), surplusAdvice(pool.Held))))
	}
}
