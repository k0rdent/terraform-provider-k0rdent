package provider

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// Under `keep`, the wait gives back the last tenth of the create's budget, at
// most keptFillReserveMax, so a kept create records what it kept before the
// user's deadline. Without `keep`, or without a deadline, nothing changes.
func TestAKeptCreateReservesTheEndOfItsBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		keep    bool
		reserve time.Duration
	}{
		{name: "a tenth of a short budget", budget: time.Second, keep: true, reserve: 100 * time.Millisecond},
		{name: "capped on a long budget", budget: 2 * time.Hour, keep: true, reserve: keptFillReserveMax},
		{name: "nothing without keep", budget: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent, cancel := context.WithTimeout(context.Background(), tc.budget)
			defer cancel()
			end, _ := parent.Deadline()
			ctx, release := keptFillReserve(parent, tc.keep)
			defer release()
			got, ok := ctx.Deadline()
			if !ok {
				t.Fatal("the wait lost its deadline")
			}
			// The budget left shrinks a little before the reserve is taken.
			if held := end.Sub(got); held > tc.reserve || held < tc.reserve-10*time.Millisecond {
				t.Errorf("reserve = %s, want %s", held, tc.reserve)
			}
		})
	}
	ctx, release := keptFillReserve(context.Background(), true)
	defer release()
	if _, ok := ctx.Deadline(); ok {
		t.Error("a create without a deadline gained one")
	}
}

// A create that stops without being kept, such as one that reaches its
// default timeout, leaves a tainted row. The pool sets its plan left unknown
// are recorded from the last answer that proved the cluster, the readback's
// or else the wait's, without a request: the deadline has passed by then.
// Without such an answer they're left as planned. The wait's answer gives
// its pools' sets even when its CA certificate doesn't decode.
func TestATaintedCreateRecordsThePoolSetsItRead(t *testing.T) {
	gpu, other := map[string]string{"accelerator": "gpu"}, map[string]string{"role": "readback"}
	held := cluster.Observation{NodePools: []cluster.Pool{livePool("workers", gpu, taint("gpu", "", "NoSchedule"))}}
	held.Id = "c1"
	badCA, notPEM := held, "not-a-certificate"
	badCA.ControlPlane = &k0rdent.ClusterControlPlane{Endpoint: &k0rdent.ClusterEndpoint{CaCertificate: &notPEM}}
	for _, tc := range []struct {
		name      string
		held      *cluster.Observation
		projected map[string]string
		want      map[string]string
	}{
		{"the wait's answer", &held, nil, gpu},
		{"the wait's answer with a CA that doesn't decode", &badCA, nil, gpu},
		{"the readback's answer", &held, other, other},
		{"no answer", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, deadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer deadline()
			c := timedOutCreate(ctx, t, tc.held, tc.projected)
			var stopped diag.Diagnostics
			stopped.AddError("The cluster did not become ready", "timeout")
			c.recordKeptCluster(ctx, clusterTarget{}, clusterCreateRecovery{waitErr: context.DeadlineExceeded}, createVerdict{diagnostics: stopped}, &createRecord{})
			if c.resp.Diagnostics.HasError() {
				t.Fatal(c.resp.Diagnostics)
			}
			checkRecordedWorkerSets(ctx, t, c.resp.State, tc.want)
		})
	}
}

// timedOutCreate is a create of one `workers` pool whose sets it planned
// unknown, with held as the wait's last answer and, when projected isn't
// nil, a readback that read those labels.
func timedOutCreate(ctx context.Context, t *testing.T, held *cluster.Observation, projected map[string]string) clusterCreate {
	t.Helper()
	raw, s := testValue(t, &clusterResource{}, clusterValues(verRef(2), "", 1, ""))
	c := clusterCreate{
		r:        &clusterResource{},
		model:    clusterModel{NodePool: plannedWorkers(t, nil, true)},
		observed: &clusterCreateObservation{uid: "uid-1", held: held},
		resp:     &resource.CreateResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}},
	}
	if diags := c.resp.State.SetAttribute(ctx, path.Root(nameNodePool), c.model.NodePool); diags.HasError() {
		t.Fatal(diags)
	}
	if projected != nil {
		c.observed.projected = &clusterModel{NodePool: plannedWorkers(t, projected, false)}
	}
	return c
}

// checkRecordedWorkerSets checks that state records the `workers` labels
// want and known effective_taints, or leaves both unknown when want is nil.
func checkRecordedWorkerSets(ctx context.Context, t *testing.T, state tfsdk.State, want map[string]string) {
	t.Helper()
	var labels, taints attr.Value
	workers := path.Root(nameNodePool).AtMapKey("workers")
	state.GetAttribute(ctx, workers.AtName(nameLabels), &labels)
	state.GetAttribute(ctx, workers.AtName(nameEffectiveTaints), &taints)
	if want == nil {
		if !labels.IsUnknown() || !taints.IsUnknown() {
			t.Fatalf("recorded labels %s and taints %s, want both left unknown", labels, taints)
		}
		return
	}
	elems := map[string]attr.Value{}
	for k, v := range want {
		elems[k] = types.StringValue(v)
	}
	if !labels.Equal(types.MapValueMust(types.StringType, elems)) || taints.IsUnknown() {
		t.Fatalf("recorded labels %s and taints %s, want labels %v and known taints", labels, taints, want)
	}
}
