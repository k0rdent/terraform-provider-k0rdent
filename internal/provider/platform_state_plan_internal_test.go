package provider

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const tenantPool = ownedRegionPath + "/networking/address-pools/tenant"

// poolTakesOnly lets the pool give only subnets from /25 on.
func (p *ownedPlatform) poolTakesOnly() {
	p.reshaped = map[string]func(map[string]any){tenantPool: func(pool map[string]any) {
		pool["minPrefixLength"], pool["maxPrefixLength"] = 25, 28
	}}
}

// subnetWhosePoolChanged is a row of a subnet whose create failed, and whose
// pool gives no more subnets of its size.
func subnetWhosePoolChanged(t *testing.T, row ownership.Row) *ownedWorld {
	t.Helper()
	w := start(t, ownership.Subnet, row, ownership.FailedCreate, ownership.TokenProof)
	w.p.poolTakesOnly()
	return w
}

// The configuration didn't change, so the plan may only warn. The replacement
// compares the pool before it deletes the subnet.
func TestAPoolThatChangedStopsTheReplacementAndNotTheDestroy(t *testing.T) {
	t.Parallel()
	for _, row := range []ownership.Row{ownership.UnfinishedRow, ownership.TaintedRow} {
		t.Run(string(row)+"/apply", func(t *testing.T) {
			t.Parallel()
			w := subnetWhosePoolChanged(t, row)
			uid := w.uid
			done := w.apply()
			if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || w.sent() != "" {
				t.Fatalf("want a refusal of the apply and no request, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
			}
			containsAll(t, "the warnings of the plan", strings.Join(done.planWarns, "\n"), "prefix_length", "/25 to /28")
			containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "prefix_length", "nothing was sent")
			w.keeps(uid)
		})
		t.Run(string(row)+"/destroy", func(t *testing.T) {
			t.Parallel()
			w := subnetWhosePoolChanged(t, row)
			w.tornDown(w.core().destroy(t.Context(), w.row))
		})
	}
}

// The plan found a subnet to take over, so it didn't need the pool. Once that
// one is gone the create needs it again.
func TestAPoolIsComparedOnceTheDestinationIsGone(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	w := destinationWorld(t, destination{kind: ownership.Subnet}, sinceThePlan, 1, api)
	w.between = func() {
		path := w.kind.collection + "/" + w.next.id
		w.p.must(http.MethodDelete, path, nil)
		w.p.await(path, "")
		w.p.poolTakesOnly()
	}
	w.keepsItsObject()
}

// A size that the pool never gave this configuration is the user's own edit.
func TestAPoolStillRefusesAnotherSizeAtPlan(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Subnet, ownership.ReadyRow, ownership.Ready, ownership.TokenProof)
	w.p.poolTakesOnly()
	w.set(map[string]any{"prefix_length": 23, allowReplaceAttribute: true})
	if done := w.apply(); len(done.planErrs) == 0 || w.sent() != "" {
		t.Fatalf("want an error of the plan, sent %q: %q", w.sent(), done.applyErrs)
	}
}

// peeringWhoseRemoteIsGone models a peering to a missing VPC in the same
// project. If the peering is also gone, the case models its removal
// with the remote VPC.
func peeringWhoseRemoteIsGone(t *testing.T, row ownership.Row, live ownership.Live) *ownedWorld {
	t.Helper()
	w := start(t, ownership.VPCPeering, row, live, ownership.TokenProof)
	w.set(map[string]any{nameRemoteVPC: "vpc-gone"})
	w.p.forget()
	return w
}

func TestARemoteVPCThatIsGoneStopsTheApplyAndNotTheDestroy(t *testing.T) {
	t.Parallel()
	const missing = "Remote VPC not found"
	t.Run("create", func(t *testing.T) {
		t.Parallel()
		w := peeringWhoseRemoteIsGone(t, ownership.NoRow, ownership.Absent)
		done := w.apply()
		if len(done.planErrs) > 0 || w.sent() != "" || done.row != nil {
			t.Fatalf("want no error of the plan and no request, sent %q: %q", w.sent(), done.planErrs)
		}
		containsAll(t, "the warnings of the plan", strings.Join(done.planWarns, "\n"), missing)
		containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), missing)
	})
	t.Run("replacement", func(t *testing.T) {
		t.Parallel()
		w := peeringWhoseRemoteIsGone(t, ownership.ReadyRow, ownership.Ready)
		uid := w.uid
		done := w.apply()
		if len(done.planErrs) > 0 || w.sent() != "" {
			t.Fatalf("want no error of the plan and no request, sent %q: %q", w.sent(), done.planErrs)
		}
		containsAll(t, "the warnings of the plan", strings.Join(done.planWarns, "\n"), missing)
		containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), missing, "nothing was sent")
		w.keeps(uid)
	})
	for name, c := range map[string]struct {
		row  ownership.Row
		live ownership.Live
		sent string
	}{
		"destroy":                   {ownership.TaintedRow, ownership.Ready, coreDelete},
		"destroy of a gone peering": {ownership.ReadyRow, ownership.Absent, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := peeringWhoseRemoteIsGone(t, c.row, c.live)
			done := w.core().destroy(t.Context(), w.row)
			if done.failed() || done.row != nil || w.sent() != c.sent {
				t.Errorf("the destroy left a row (%t) or sent %q: %q %q", done.row != nil, w.sent(), done.planErrs, done.applyErrs)
			}
		})
	}
}
