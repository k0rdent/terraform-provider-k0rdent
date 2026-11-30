package acceptance

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// noReservation in a cluster's display name has the fake refuse its scales
// as a pool with no infrastructure reservation is refused, which is every
// pool on a stack with no hardware.
const noReservation = "fake-no-reservation"

// A pool with no reservation can't grow from one node or shrink at all. The
// apply fails with the platform's reason and what to do about it, nothing
// changes, and state keeps the count the cluster has, so the plan that
// follows proposes the same scale again rather than calling it done.
func TestAccClusterScaleWithoutAReservationFails(t *testing.T) {
	t.Parallel()
	const name = "acc-no-reservation"
	config := func(count int) string {
		return strings.Replace(clusterConfig(name, count), `display_name = "acceptance"`,
			`display_name = "`+noReservation+`"`, 1)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: config(2),
				Check:  resource.TestCheckResourceAttr(clusterAddr, "node_pool.gpu-workers.node_count", "2"),
			},
			{
				Config: config(3),
				ExpectError: regexp.MustCompile(`(?s)Could not scale the cluster.*has\s+no\s+reservation\s+and\s+2\s+existing\s+node\(s\)` +
					`.*Nothing\s+was\s+written\..*State\s+holds\s+the\s+last\s+node\s+counts.*set\s+` + "`node_count`" + `\s+back`),
			},
			{Config: config(2), PlanOnly: true},
			{
				Config: config(1),
				ExpectError: regexp.MustCompile(`(?s)Could not scale the cluster.*scale-down\s+requires\s+a\s+bound\s+infrastructure\s+reservation` +
					`.*Nothing\s+was\s+written\.`),
			},
			{Config: config(2), PlanOnly: true},
		},
	})
}

// The same refusal through the CLI, without a refresh to paper over what the
// failed apply saved: state still holds the count the cluster has, so a plan
// that doesn't read the platform agrees with the one that does.
func TestAccClusterScaleWithoutAReservationKeepsState(t *testing.T) {
	t.Parallel()
	const name = "acc-no-reservation-cli"
	config := func(count int) string {
		return strings.Replace(clusterConfig(name, count), `display_name = "acceptance"`,
			`display_name = "`+noReservation+`"`, 1)
	}
	c := newCLIRun(t)
	c.write(config(2))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the create failed:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("the destroy failed:\n%s", out)
		}
	})
	c.write(config(3))
	if out, ok := c.run("apply", "-auto-approve"); ok {
		t.Fatalf("the scale to 3 applied, and the pool has no reservation:\n%s", out)
	}
	out, ok := c.run("state", "show", clusterType+".test")
	if !ok {
		t.Fatalf("state show failed:\n%s", out)
	}
	mustSay(t, "the state after the refused scale", out, `"gpu-workers" = { node_count = 2 }`)
	c.write(config(2))
	if out, code := c.runCode("plan", "-refresh=false", "-detailed-exitcode"); code != 0 {
		t.Errorf("a plan back at 2 without a refresh exits %d, want 0:\n%s", code, out)
	}
}

// One apply that grows a pool from zero, which a pool with no reservation
// admits, and shrinks another, which it refuses. The first scale went
// through, so state holds the counts the cluster has after it, not the ones
// from before the apply, and a plan without a refresh agrees.
func TestAccClusterScaleRefusedAfterAnotherWentThroughKeepsIt(t *testing.T) {
	t.Parallel()
	const name = "acc-no-reservation-mixed"
	config := func(workers, batch int) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = "/v1/regions/us-texas-1/compute/cluster-types/gpu-mixed-pools"
  display_name = %q
  node_pool = {
    workers = { node_count = %d }
    batch   = { node_count = %d }
  }
}
`, clusterType, name, noReservation, workers, batch)
	}
	c := newCLIRun(t)
	c.write(config(2, 0))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the create failed:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("the destroy failed:\n%s", out)
		}
	})
	c.write(config(1, 1))
	out, ok := c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the shrink of workers applied, and the pool has no reservation:\n%s", out)
	}
	mustSay(t, "the refused apply", out, "The scale request was sent. Nothing more was written.",
		"State holds the last node counts the provider confirmed", "reads the counts the cluster has now")
	if out, ok = c.run("state", "show", clusterType+".test"); !ok {
		t.Fatalf("state show failed:\n%s", out)
	}
	mustSay(t, "the state after the refused scale", out, `"batch" = { node_count = 1 }`, `"workers" = { node_count = 2 }`)
	c.write(config(2, 1))
	if out, code := c.runCode("plan", "-refresh=false", "-detailed-exitcode"); code != 0 {
		t.Errorf("a plan at the cluster's counts without a refresh exits %d, want 0:\n%s", code, out)
	}
}
