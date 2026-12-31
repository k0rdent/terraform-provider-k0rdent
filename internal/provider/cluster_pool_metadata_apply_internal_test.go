package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

func labelSet(m map[string]string) *k0rdent.NodeLabels {
	l := k0rdent.NodeLabels(m)
	return &l
}

// An update planned against a recorded base sends a set only while the
// platform still holds that base, and sends nothing for a set already at
// the planned value. A pool with no recorded base is sent as before.
func TestPoolMetadataEntriesRefuseASetChangedAfterThePlan(t *testing.T) {
	want := map[string]poolMetadata{"workers": {labels: labelSet(map[string]string{"role": "next"})}}
	base := map[string]poolMetadata{"workers": {labels: labelSet(map[string]string{"role": "declared"})}}
	for _, tc := range []struct {
		name    string
		base    map[string]poolMetadata
		live    map[string]string
		entries int
		refused bool
	}{
		{"live at the base", base, map[string]string{"role": "declared"}, 1, false},
		{"live changed elsewhere", base, map[string]string{"role": "other"}, 0, true},
		{"live already planned", base, map[string]string{"role": "next"}, 0, false},
		{"no recorded base", nil, map[string]string{"role": "other"}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &clusterUpdate{resp: &resource.UpdateResponse{}, poolMetadata: want, poolMetadataBase: tc.base}
			entries, ok := u.poolMetadataEntries(cluster.Observation{NodePools: []cluster.Pool{livePool("workers", tc.live)}})
			if ok == tc.refused || len(entries) != tc.entries {
				t.Fatalf("entries %v, ok %v (%s), want %d entries and refused %v", entries, ok, strings.Join(errorSummaries(u.resp.Diagnostics), "; "), tc.entries, tc.refused)
			}
			if tc.refused && !strings.Contains(strings.Join(errorSummaries(u.resp.Diagnostics), "; "), "changed after the plan") {
				t.Fatalf("refusal said %q", strings.Join(errorSummaries(u.resp.Diagnostics), "; "))
			}
		})
	}
}

// The write permit checks a nodePools update against its own read, the last
// before the PATCH: a set changed after the confirmation read is refused, as
// is a pool the read no longer reports. A set at the base or already at the
// planned value passes, and a write without pool entries isn't checked.
func TestPoolMetadataPermitChecksItsOwnRead(t *testing.T) {
	entries := []k0rdent.ClusterNodePoolUpdate{{Id: "workers", Labels: labelSet(map[string]string{"role": "next"})}}
	u := &clusterUpdate{poolMetadataBase: map[string]poolMetadata{"workers": {labels: labelSet(map[string]string{"role": "declared"})}}}
	for _, tc := range []struct {
		name    string
		entries []k0rdent.ClusterNodePoolUpdate
		live    []cluster.Pool
		says    string
	}{
		{"at the base", entries, []cluster.Pool{livePool("workers", map[string]string{"role": "declared"})}, ""},
		{"already planned", entries, []cluster.Pool{livePool("workers", map[string]string{"role": "next"})}, ""},
		{"changed elsewhere", entries, []cluster.Pool{livePool("workers", map[string]string{"role": "other"})}, `node pool "workers" labels changed since the plan`},
		{"not reported", entries, []cluster.Pool{livePool("other", nil)}, `no longer reports node pool "workers"`},
		{"another write", nil, []cluster.Pool{livePool("workers", map[string]string{"role": "other"})}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.entries != nil {
				ctx = context.WithValue(ctx, clusterPoolMetadataPatchKey{}, tc.entries)
			}
			err := u.checkPoolMetadataBase(ctx, cluster.Observation{NodePools: tc.live})
			if tc.says == "" && err != nil || tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)) {
				t.Fatalf("permit check said %v, want %q", err, tc.says)
			}
		})
	}
}

// Admission refuses, before any write, labels or taints for a pool that only
// the update's upgrade brings, unless they equal the sets the pool gets from
// the first version on the way that lists it: from version 1 to 4, the
// `system` pool appears at 2 with none and keeps them through 4, whose
// default is `role = "v4"`. A pool the bound version lists is one the
// cluster has, so a read that leaves it out is refused as unreported, even
// with sets equal to the target's defaults. Without an upgrade a missing pool
// is unreported too, and a route that can't be read refuses the sets.
func TestAdmitPoolMetadataForAPoolTheReadLeavesOut(t *testing.T) {
	none, v4 := labelSet(map[string]string{}), labelSet(map[string]string{"role": "v4"})
	for _, tc := range []struct {
		name   string
		target int
		pool   string
		labels *k0rdent.NodeLabels
		says   string
		broken bool
	}{
		{"other sets", 2, "system", labelSet(map[string]string{"role": "system"}), "Labels and taints need an existing node pool", false},
		{"first version's defaults", 4, "system", none, "", false},
		{"target's defaults only", 4, "system", v4, "Labels and taints need an existing node pool", false},
		{"existing pool", 4, "workers", none, "didn't report the node pools", false},
		{"same version", 1, "system", none, "didn't report the node pools", false},
		{"unreadable route", 4, "system", none, "Could not read", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &upgradeAPI{bound: 1, state: "active", workers: 1, decorateVersion: systemPoolFrom(2, 4)}
			if tc.broken {
				api.versionStatus = map[int]int{2: http.StatusInternalServerError}
			}
			u := &clusterUpdate{
				r:            withMeta(&clusterResource{}, testClusterMeta(t, api.serve(t).URL, time.Minute)),
				h:            heldCluster{target: clusterTarget{region: "test", project: "test"}},
				req:          &resource.UpdateRequest{},
				resp:         &resource.UpdateResponse{},
				plan:         clusterModel{ClusterType: types.StringValue(verRef(tc.target))},
				state:        clusterModel{ClusterTypeResolved: types.StringValue(verRef(1)), State: types.StringValue(settledState)},
				poolMetadata: map[string]poolMetadata{tc.pool: {labels: tc.labels}},
				confirmation: clusterNow{found: true},
				live:         cluster.Observation{NodePools: []cluster.Pool{livePool("other", nil)}},
			}
			checkAdmittedOrRefused(t, u, tc.says)
		})
	}
}

// checkAdmittedOrRefused admits u's writes and checks that it drops them all
// when says is empty, and otherwise refuses saying it.
func checkAdmittedOrRefused(t *testing.T, u *clusterUpdate, says string) {
	t.Helper()
	admitted := u.admitPoolMetadata(t.Context())
	said := strings.Join(errorSummaries(u.resp.Diagnostics), "; ")
	switch {
	case says == "" && (!admitted || len(u.poolMetadata) != 0):
		t.Fatalf("admitted %v (%s) with writes %v, want the write dropped", admitted, said, u.poolMetadata)
	case says != "" && (admitted || !strings.Contains(said, says)):
		t.Fatalf("admitted %v (%s), want a refusal saying %q", admitted, said, says)
	}
}

// systemPoolFrom lists a `system` worker pool from version since on, with
// `role = "vN"` labels from version relabel on.
func systemPoolFrom(since, relabel int) func(int, map[string]any) {
	return func(n int, body map[string]any) {
		if n < since {
			return
		}
		pool := map[string]any{"id": "system", "role": "worker", "nodeCountMin": 1, "nodeCountMax": 1}
		if n >= relabel {
			pool["labels"] = map[string]string{"role": fmt.Sprint("v", n)}
		}
		if pools, ok := body["nodePools"].([]any); ok {
			body["nodePools"] = append(pools, pool)
		}
	}
}

// An upgrade whose plan shows a pool keeping the labels and effective_taints
// state records is refused before anything is sent when the platform reports
// others: applying it would record the plan's sets over them. A field the
// configuration sets plans the configuration's value and isn't checked, nor
// is an update without an upgrade, or a plan that leaves the sets unknown.
func TestAdmitPoolMetadataRefusesKeptSetsChangedElsewhere(t *testing.T) {
	ctx := t.Context()
	base, other := map[string]string{"role": "base"}, map[string]string{"role": "other"}
	outside := k0rdent.NodeTaint{Key: "outside", Effect: "NoSchedule"}
	for _, tc := range []struct {
		name       string
		target     int
		unknown    bool
		configured bool
		live       cluster.Pool
		says       string
	}{
		{"unchanged", 2, false, false, livePool("workers", base), ""},
		{"labels changed", 2, false, false, livePool("workers", other), "`node_pool[\"workers\"].labels`"},
		{"taints added", 2, false, false, livePool("workers", base, outside), "`node_pool[\"workers\"].effective_taints`"},
		{"labels configured", 2, false, true, livePool("workers", other), ""},
		{"no upgrade", 1, false, false, livePool("workers", other), ""},
		{"unknown", 2, true, false, livePool("workers", other), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &clusterUpdate{
				req:   &resource.UpdateRequest{Config: workersConfig(t, tc.configured)},
				resp:  &resource.UpdateResponse{},
				h:     heldCluster{uid: "uid-1"},
				plan:  clusterModel{ClusterType: types.StringValue(verRef(tc.target)), NodePool: plannedWorkers(t, base, tc.unknown)},
				prior: clusterModel{UID: types.StringValue("uid-1"), NodePool: plannedWorkers(t, base, false)},
				state: clusterModel{ClusterTypeResolved: types.StringValue(verRef(1)), State: types.StringValue(settledState)},
				live:  cluster.Observation{NodePools: []cluster.Pool{tc.live}},

				confirmation: clusterNow{found: true},
			}
			admitted := u.admitPoolMetadata(ctx)
			said := ""
			for _, d := range u.resp.Diagnostics.Errors() {
				said += d.Detail()
			}
			if tc.says == "" && !admitted || tc.says != "" && (admitted || !strings.Contains(said, tc.says) || !strings.Contains(said, "changed since the plan")) {
				t.Fatalf("admitted %v (%s), want a refusal naming %q", admitted, said, tc.says)
			}
		})
	}
}

func TestSatisfiedUpgradeAdoptsChangedKeptSets(t *testing.T) {
	base := plannedWorkers(t, map[string]string{"role": "base"}, false)
	u := &clusterUpdate{
		req:   &resource.UpdateRequest{Config: workersConfig(t, false)},
		h:     heldCluster{uid: "uid-1"},
		plan:  clusterModel{ClusterType: types.StringValue(verRef(2)), NodePool: base},
		prior: clusterModel{UID: types.StringValue("uid-1"), ClusterTypeResolved: types.StringValue(verRef(1)), NodePool: base},
	}
	target := verRef(2)
	live := cluster.Observation{
		NodePools: []cluster.Pool{livePool("workers", map[string]string{"role": "other"})},
	}
	live.ClusterType = &target
	ctx := context.WithValue(t.Context(), clusterUpgradeRequestKey{}, true)
	if err := u.checkWriteBase(ctx, live); !errors.Is(err, errClusterUpgradeSatisfied) {
		t.Fatalf("checkWriteBase returned %v, want %v", err, errClusterUpgradeSatisfied)
	}
}

// workersConfig is a configuration with one `workers` pool, which sets
// `labels = { role = "base" }` when labels is true.
func workersConfig(t *testing.T, labels bool) tfsdk.Config {
	t.Helper()
	values := clusterValues(verRef(2), "", 1, "")
	if labels {
		set := tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{"role": str("base")})
		pool := withValues(t, clusterPoolTFValue(1), map[string]tftypes.Value{nameLabels: set})
		values[nameNodePool] = tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{"workers": pool})
	}
	raw, s := testValue(t, &clusterResource{}, values)
	return tfsdk.Config{Raw: raw, Schema: s.Schema}
}

// plannedWorkers is a node_pool with one `workers` pool whose labels are
// labels and whose effective_taints are none, both unknown when unknown.
func plannedWorkers(t *testing.T, labels map[string]string, unknown bool) types.Map {
	t.Helper()
	pool := map[string]attr.Value{
		nameNodeCount:       types.Int64Value(1),
		nameLabels:          types.MapValueMust(types.StringType, map[string]attr.Value{}),
		nameTaints:          types.ListNull(nodeTaintObjectType()),
		nameEffectiveTaints: types.ListNull(nodeTaintObjectType()),
	}
	elems := map[string]attr.Value{}
	for k, v := range labels {
		elems[k] = types.StringValue(v)
	}
	pool[nameLabels] = types.MapValueMust(types.StringType, elems)
	if unknown {
		pool[nameLabels] = types.MapUnknown(types.StringType)
		pool[nameEffectiveTaints] = types.ListUnknown(nodeTaintObjectType())
	}
	obj, diags := types.ObjectValue(clusterNodePoolObjectType().AttrTypes, pool)
	if diags.HasError() {
		t.Fatal(diags.Errors())
	}
	return types.MapValueMust(clusterNodePoolObjectType(), map[string]attr.Value{"workers": obj})
}

// A create that sets one of a pool's sets and leaves the other to a
// ClusterType default carrying a key reserved on the pool's machines is
// refused, naming the field to set. Setting both, or the reserved one, passes,
// and so does setting the other to a value that resolves during apply.
func TestInheritedReservedKeyRefusedAtCreate(t *testing.T) {
	var pool template.ClusterTypeNodePool
	pool.Id = "workers"
	pool.Labels = labelSet(map[string]string{"cluster.x-k8s.io/owned": "legacy"})
	pool.Taints = &[]k0rdent.NodeTaint{taint("node.kubernetes.io/not-ready", "", "NoExecute")}
	none := []k0rdent.NodeTaint{}
	for _, tc := range []struct {
		name    string
		sent    poolMetadata
		written fieldsSet
		says    string
	}{
		{"taints only", poolMetadata{taints: &none}, fieldsSet{taints: true}, "leaves out `labels`"},
		{"labels only", poolMetadata{labels: labelSet(map[string]string{"role": "a"})}, fieldsSet{labels: true}, "leaves out `taints`"},
		{"both", poolMetadata{labels: labelSet(map[string]string{}), taints: &none}, fieldsSet{labels: true, taints: true}, ""},
		{"taints late", poolMetadata{labels: labelSet(map[string]string{"role": "a"})}, fieldsSet{labels: true, taints: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			refuseInheritedReservedKey(&diags, "workers", pool, tc.sent, tc.written)
			got := ""
			for _, d := range diags.Errors() {
				got += d.Detail()
			}
			if tc.says == "" && got != "" || tc.says != "" && !strings.Contains(got, tc.says) {
				t.Fatalf("refusal %q, want one containing %q", got, tc.says)
			}
		})
	}
}

// An upgrade that clears the taints the configuration removed plans the
// clear's outcome, empty `effective_taints`, not taints the upgrade keeps.
// Admission checks the clear as the write it is, against the taints the plan
// was made from: it's admitted while the platform still holds them and
// refused once another client changed them.
func TestAdmitPoolMetadataChecksAScheduledClearAsAWrite(t *testing.T) {
	base := map[string]string{"role": "base"}
	outside, other := k0rdent.NodeTaint{Key: "outside", Effect: "NoSchedule"}, k0rdent.NodeTaint{Key: "other", Effect: "NoSchedule"}
	for _, tc := range []struct {
		name string
		live cluster.Pool
		says string
	}{
		{"taints as planned", livePool("workers", base, outside), ""},
		{"taints changed after the plan", livePool("workers", base, other), "no longer the ones this plan was made from"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			none := []k0rdent.NodeTaint{}
			u := &clusterUpdate{
				req:              &resource.UpdateRequest{Config: workersConfig(t, false)},
				resp:             &resource.UpdateResponse{},
				h:                heldCluster{uid: "uid-1"},
				plan:             clusterModel{ClusterType: types.StringValue(verRef(2)), NodePool: plannedWorkers(t, base, false)},
				prior:            clusterModel{UID: types.StringValue("uid-1"), NodePool: plannedWorkers(t, base, false)},
				state:            clusterModel{ClusterTypeResolved: types.StringValue(verRef(1)), State: types.StringValue(settledState)},
				confirmation:     clusterNow{found: true},
				live:             cluster.Observation{NodePools: []cluster.Pool{tc.live}},
				poolMetadata:     map[string]poolMetadata{"workers": {taints: &none}},
				poolMetadataBase: map[string]poolMetadata{"workers": {labels: labelSet(base), taints: &[]k0rdent.NodeTaint{outside}}},
			}
			admitted := u.admitPoolMetadata(t.Context())
			said := ""
			for _, d := range u.resp.Diagnostics.Errors() {
				said += d.Detail()
			}
			switch {
			case tc.says == "" && (!admitted || u.poolMetadata["workers"].taints == nil):
				t.Fatalf("admitted %v (%s) with writes %v, want the clear admitted", admitted, said, u.poolMetadata)
			case tc.says != "" && (admitted || !strings.Contains(strings.Join(strings.Fields(said), " "), tc.says)):
				t.Fatalf("admitted %v (%s), want a refusal saying %q", admitted, said, tc.says)
			}
		})
	}
}

// A read before an upgrade that leaves out a pool state records can't show
// whether the sets the plan shows it keeping changed, so the upgrade is
// refused with nothing sent. A read that leaves out the whole `nodePools`
// field leaves out every such pool, and is refused the same way. A pool state
// doesn't record, one the upgrade adds, has no sets to check, and neither has
// an update that read nothing before it.
func TestAdmitPoolMetadataRefusesAReadLeavingOutAKeptPool(t *testing.T) {
	base := map[string]string{"role": "base"}
	recorded, none := plannedWorkers(t, base, false), types.MapValueMust(clusterNodePoolObjectType(), map[string]attr.Value{})
	others := []cluster.Pool{livePool("other", nil)}
	for _, tc := range []struct {
		name  string
		prior types.Map
		read  bool
		pools []cluster.Pool
		says  string
	}{
		{"pool state records", recorded, true, others, "didn't report the node pools"},
		{"pool the upgrade adds", none, true, others, ""},
		{"read without the nodePools field", recorded, true, nil, "didn't report the node pools"},
		{"pool the upgrade adds, read without the field", none, true, nil, ""},
		{"no read", recorded, false, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &clusterUpdate{
				req:   &resource.UpdateRequest{Config: workersConfig(t, false)},
				resp:  &resource.UpdateResponse{},
				h:     heldCluster{uid: "uid-1"},
				plan:  clusterModel{ClusterType: types.StringValue(verRef(2)), NodePool: plannedWorkers(t, base, false)},
				prior: clusterModel{UID: types.StringValue("uid-1"), NodePool: tc.prior},
				state: clusterModel{ClusterTypeResolved: types.StringValue(verRef(1)), State: types.StringValue(settledState)},
				live:  cluster.Observation{NodePools: tc.pools},

				confirmation: clusterNow{found: tc.read},
			}
			checkAdmittedOrRefused(t, u, tc.says)
		})
	}
}

// Without an upgrade, a read before a pool's labels are written that answers
// without its `nodePools` field reports no pool, so apply can't check the
// set it would replace. The write is refused with nothing sent, as it is when
// the read leaves out that pool alone.
func TestAdmitPoolMetadataRefusesAWriteAfterAReadWithoutNodePools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pools []cluster.Pool
	}{
		{"read leaving out the pool", []cluster.Pool{livePool("other", nil)}},
		{"read without the nodePools field", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &clusterUpdate{
				req:          &resource.UpdateRequest{},
				resp:         &resource.UpdateResponse{},
				plan:         clusterModel{ClusterType: types.StringValue(verRef(1))},
				state:        clusterModel{ClusterTypeResolved: types.StringValue(verRef(1)), State: types.StringValue(settledState)},
				poolMetadata: map[string]poolMetadata{"workers": {labels: labelSet(map[string]string{"role": "new"})}},
				confirmation: clusterNow{found: true},
				live:         cluster.Observation{NodePools: tc.pools},
			}
			checkAdmittedOrRefused(t, u, "didn't report the node pools")
		})
	}
}

// The sets admission dropped for a pool the upgrade adds hold only while the
// route each step takes still gives them: the pool must first appear at a
// version with those sets. A route that changed, such as one now skipping a
// deprecated version, is refused before the step. A pool the bound version
// lists has already appeared, and isn't checked again.
func TestRouteGivesIntroducedSets(t *testing.T) {
	catalog := func(system map[string]string) template.ClusterType {
		var workers template.ClusterTypeNodePool
		workers.Id = "workers"
		out := template.ClusterType{NodePools: []template.ClusterTypeNodePool{workers}}
		if system != nil {
			var pool template.ClusterTypeNodePool
			pool.Id, pool.Labels = "system", labelSet(system)
			out.NodePools = append(out.NodePools, pool)
		}
		return out
	}
	v1, v2, v3 := catalog(nil), catalog(map[string]string{}), catalog(map[string]string{"role": "v3"})
	for _, tc := range []struct {
		name     string
		catalogs []template.ClusterType
		says     string
	}{
		{"first listing gives the sets", []template.ClusterType{v1, v2, v3}, ""},
		{"route skips that version", []template.ClusterType{v1, v3}, "Labels and taints need an existing node pool"},
		{"route no longer lists the pool", []template.ClusterType{v1, v1}, "Labels and taints need an existing node pool"},
		{"pool already appeared", []template.ClusterType{v3, v3}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			introduced := map[string]poolMetadata{"system": {labels: labelSet(map[string]string{})}}
			ok := routeGivesIntroducedSets(upgradeRoute{catalogs: tc.catalogs}, introduced, &diags)
			said := strings.Join(errorSummaries(diags), "; ")
			if tc.says == "" && !ok || tc.says != "" && (ok || !strings.Contains(said, tc.says)) {
				t.Fatalf("admitted %v (%s), want a refusal saying %q", ok, said, tc.says)
			}
		})
	}
}

// The time admission spends waiting out an operation the cluster was
// running counts against `timeouts.update`. The update's writes and waits
// get what's left of it, so the whole update stays within the one timeout.
func TestClusterUpdateKeepsAnEarlierCallerDeadline(t *testing.T) {
	r := withMeta(&clusterResource{}, &Meta{Wait: waitConfig{Timeout: time.Hour}})
	u := &clusterUpdate{r: r, resp: &resource.UpdateResponse{}}
	caller, cancelCaller := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancelCaller()
	ctx, cancel := u.updateContext(caller)
	defer cancel()
	want, _ := caller.Deadline()
	if got, ok := ctx.Deadline(); !ok || !got.Equal(want) {
		t.Errorf("update deadline = %s, want the caller's deadline %s", got, want)
	}
}
