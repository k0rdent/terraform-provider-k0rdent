package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// upgradeCase is a configuration the previous release applies and this build
// then plans, with an empty plan before and after a refresh.
type upgradeCase struct {
	config string
	// project is a project of the case's own, as perpetualDiffCase has.
	project string
	// drift is every attribute, by address, a refresh under this build may
	// move. Each one is a value the previous release never stored.
	drift map[string][]string
	// postRefresh checks the values in the candidate's refreshed plan.
	postRefresh []plancheck.PlanCheck
	// accept is every other finding the upgrade is meant to have.
	accept []accepted
}

// accepted is a finding an upgrade from release from is meant to have: "show
// -json", "plan fails", or a planned change as "<address> <actions>", such as
// "terraform_data.this update" or "output.cidr update".
type accepted struct{ from, finding, reason string }

const ownedTokenDigestAttr = "owned_create_token_digest"

// The first refresh of a cluster created by the previous release records its
// API endpoint, ownership digest, and UID. A kind stack's clusters report no API endpoint.
var (
	clusterReadsIDs = []string{"api_endpoint", ownedTokenDigestAttr, "uid"}
	groupReadsUID   = []string{"uid"}
)

func clusterDrift(landscape string) []string {
	if landscape == landscapeKind {
		return []string{ownedTokenDigestAttr, "uid"}
	}
	return clusterReadsIDs
}

// walkthroughDrift is upgradeCase.drift for a walkthrough directory.
func walkthroughDrift(dir, landscape string) map[string][]string {
	drift := map[string][]string{}
	switch dir {
	case "cluster", "cluster-own-project":
		drift[clusterType+".walkthrough"] = clusterDrift(landscape)
	case "full-everything":
		if landscape != landscapeKind {
			drift[instanceGroupType+".this[0]"] = groupReadsUID
		}
		fallthrough
	case "full":
		drift[clusterType+".this"] = clusterDrift(landscape)
	}
	return drift
}

func upgradeCases() map[string]upgradeCase {
	const remote = "/v1/regions/us-texas-1/projects/other/networking/vpcs/vpc-inference"
	// The previous release fails an instance group's create unless every pool is named.
	const group = "acc-prev-store-hosts"
	return map[string]upgradeCase{
		"kubernetes_cluster": {
			config: clusterConfig("acc-prev-cluster", 2),
			drift:  map[string][]string{clusterAddr: clusterReadsIDs},
			postRefresh: []plancheck.PlanCheck{
				plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey(accWorkerPool).AtMapKey("labels"), knownvalue.MapExact(map[string]knownvalue.Check{
					"accelerator":            knownvalue.StringExact("gpu"),
					"node.kubernetes.io/gpu": knownvalue.StringExact("true"),
				})),
				plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey(accWorkerPool).AtMapKey("taints"), knownvalue.Null()),
				plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey(accWorkerPool).AtMapKey("effective_taints"), knownvalue.ListExact([]knownvalue.Check{
					knownvalue.ObjectExact(map[string]knownvalue.Check{
						"key":    knownvalue.StringExact("accelerator"),
						"value":  knownvalue.Null(),
						"effect": knownvalue.StringExact("NoExecute"),
					}),
					knownvalue.ObjectExact(map[string]knownvalue.Check{
						"key":    knownvalue.StringExact("gpu"),
						"value":  knownvalue.StringExact("reserved"),
						"effect": knownvalue.StringExact("NoSchedule"),
					}),
				})),
			},
		},
		"instance_group": {config: everyPoolInstanceGroupConfig("acc-prev-group", 2, accControlPlanePool),
			drift: map[string][]string{instanceGroupAddr: groupReadsUID}},
		"file_store": {config: strings.Replace(groupStoreConfig("acc-prev-store", group, 1),
			instanceGroupConfig(group, 1), everyPoolInstanceGroupConfig(group, 1, accControlPlanePool), 1),
			drift: map[string][]string{instanceGroupAddr: groupReadsUID}},
		"subnet":         {config: subnetConfig("acc-prev-subnet-net", "acc-prev-subnet")},
		"security_group": {config: securityGroupConfig("acc-prev-sg", true)},
		"vpc_peering": {config: peeringConfig("acc-prev-peer-owner", "acc-prev-peer", remote),
			drift: map[string][]string{clusterAddr: clusterReadsIDs}},
		"vpc_security_groups": {config: vpcBindingConfig("acc-prev-bind-owner", "acc-prev-bind-sg", true),
			project: "acc-prev-binding", drift: map[string][]string{clusterAddr: clusterReadsIDs}},
		"project": {config: projectConfig("acc-prev-project", "acceptance", "upgrade")},
		"webhook_subscription": {config: webhookConfigFixedSecret(webhookURL("acc-prev"),
			[]string{"io.k0rdent.cluster.ready.v1"}, "upgrade")},
	}
}

// walkthroughAccept is upgradeCase.accept for a walkthrough directory.
var walkthroughAccept = map[string][]accepted{}

// notUpgraded is each resource type the previous release registers that no
// case puts in state on a landscape, and why.
var notUpgraded = map[string]map[string]string{
	landscapeKind: {
		fileStoreType:     "a kind stack runs no storage service, so full-everything leaves file_store off",
		instanceGroupType: "a kind stack has no server for an instance group's host",
		peeringType:       "full-everything's peering is with the instance group's VPC, which a kind stack can't build",
	},
	landscapeHardware: {
		projectType: "a project needs organizations-admin, which the landscape's service account doesn't carry",
		webhookType: "no address on a landscape serves full/'s webhook",
	},
}

// TestAccPipeline_UpgradeFromPreviousRelease applies each case with the previous
// release, then plans it with this build. Every resource type the previous
// release registers has to reach some case's state. Against the fake, the
// cases are each resource's acceptance configuration and the previous
// release's walkthrough. Against an endpoint that already exists, they're the
// walkthrough alone. TESTING.md has what each landscape leaves out.
//
// On the cluster created by the previous release's cluster/ walkthrough, this
// build sets a create token, runs an adopt-only apply after state loss, and
// applies the saved destroy plan. A hardware release run performs these checks
// first.
//
// It runs alone: the published state names the k0rdent namespace, and the
// framework's import steps fail under any but its hashicorp default.
func TestAccPipeline_UpgradeFromPreviousRelease(t *testing.T) {
	up, ok := setUpUpgrade(t)
	if !ok {
		return
	}
	up.change = upgradeChange{testmatrix.UpgradeWorkflowCase, workflowAfterUpgrade}
	from := map[string]resource.ExternalProvider{provider.ProviderTypeName: {Source: previousSource, VersionConstraint: up.previous}}
	var mu sync.Mutex
	covered, ran := map[string]bool{}, 0
	run := func(t *testing.T, c upgradeCase) {
		found, err := acceptedFor(c.accept, up.previous, up.chosen)
		if err != nil {
			t.Fatal(err)
		}
		var planned []string
		for _, f := range found {
			if f != findingShow && f != findingPlan {
				planned = append(planned, f)
			}
		}
		baseline := map[string][]string{}
		postRefresh := append([]plancheck.PlanCheck{
			plannedOnly(planned),
			driftCheck{want: c.drift, baseline: baseline, previous: up.previous},
		}, c.postRefresh...)
		steps := []resource.TestStep{
			{
				ExternalProviders: from, Config: c.config,
				ConfigStateChecks: []statecheck.StateCheck{oldState{covered: covered, mu: &mu, accepted: slices.Contains(found, findingShow)}},
				ConfigPlanChecks:  resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{driftCheck{seen: baseline}}},
			},
			{
				ProtoV6ProviderFactories: protoV6, Config: c.config, PlanOnly: true, ExpectNonEmptyPlan: len(planned) > 0,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPreRefresh:  []plancheck.PlanCheck{plannedOnly(planned)},
					PostApplyPostRefresh: postRefresh,
				},
			},
		}
		destroy := resource.TestStep{ProtoV6ProviderFactories: protoV6, Config: c.config, Destroy: true}
		if slices.Contains(found, findingPlan) {
			steps[1].ExpectError = regexp.MustCompile(`.`)
			destroy = resource.TestStep{ExternalProviders: from, Config: c.config, Destroy: true}
		}
		if slices.Contains(found, findingPlan) {
			steps = append(steps, destroy)
		}
		if c.project != "" {
			steps = stepsInProject(ownProject(t, c.project), steps)
		}
		resource.Test(t, resource.TestCase{Steps: steps, WorkingDir: up.workDir(t)})
		if !t.Skipped() {
			mu.Lock()
			ran++
			mu.Unlock()
		}
	}
	cases := upgradeCases()
	if up.landscape != landscapeFake || up.partial {
		cases = nil
	}
	t.Run("case", func(t *testing.T) {
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				run(t, c)
			})
		}
	})
	ran += up.runWalkthroughs(t, func(state *tfjson.State) {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range state.Values.RootModule.Resources {
			if r.Mode == "managed" && strings.HasSuffix(r.ProviderName, "/"+provider.ProviderTypeName) {
				covered[r.Type] = true
			}
		}
	})
	if up.partial {
		t.Log(testmatrix.UpgradePartialRun)
		return
	}
	if total := len(cases) + len(up.dirs); ran < total || t.Failed() {
		t.Logf("coverage not checked: a case failed, or %d of %d ran unskipped", ran, total)
		return
	}
	for _, typ := range previousReleaseTypes(t, up.previous) {
		why, listed := up.omitted[typ]
		switch {
		case !covered[typ] && !listed:
			t.Errorf("%s %s registers %s, and no upgrade case puts it in state on %s", provider.ProviderTypeName, up.previous, typ, up.landscape)
		case covered[typ] && listed:
			t.Errorf("notUpgraded lists %s on %s (%s), and a case covers it", typ, up.landscape, why)
		}
	}
}

const (
	findingShow = "show -json"
	findingPlan = "plan fails"
)

// acceptedFor is what accept lets through from previous. An entry for any
// other release fails, so it goes once that release isn't the one upgraded
// from, unless PREVIOUS chose the release, when it's left out.
func acceptedFor(accept []accepted, previous string, chosen bool) ([]string, error) {
	var found []string
	for _, a := range accept {
		if a.from != previous && chosen && a.reason != "" {
			continue
		}
		if a.from != previous || a.reason == "" {
			return nil, fmt.Errorf("an accepted %q is from %q with reason %q, and the upgrade is from %s with a reason", a.finding, a.from, a.reason, previous)
		}
		found = append(found, a.finding)
	}
	return found, nil
}

// sameFindings fails unless found and want hold the same findings.
func sameFindings(what string, found, want []string) error {
	found, want = slices.Sorted(slices.Values(found)), slices.Sorted(slices.Values(want))
	if !slices.Equal(found, want) {
		return fmt.Errorf("%s: this build found %q, and the case accepts %q", what, found, want)
	}
	return nil
}

// plannedOnly fails unless the plan's changes are exactly the accepted ones.
type plannedOnly []string

func (want plannedOnly) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	resp.Error = sameFindings("planned changes", plannedFindings(req.Plan), want)
}

// plannedFindings is every change p plans, resource and output.
func plannedFindings(p *tfjson.Plan) []string {
	var found []string
	for _, rc := range p.ResourceChanges {
		if !rc.Change.Actions.NoOp() {
			found = append(found, fmt.Sprintf("%s %s", rc.Address, joinActions(rc.Change.Actions)))
		}
	}
	for name, c := range p.OutputChanges {
		if !c.Actions.NoOp() {
			found = append(found, fmt.Sprintf("output.%s %s", name, joinActions(c.Actions)))
		}
	}
	return found
}

func joinActions[S ~[]E, E ~string](actions S) string {
	parts := make([]string, len(actions))
	for i, a := range actions {
		parts[i] = string(a)
	}
	return strings.Join(parts, "+")
}

// driftCheck records a refresh's drift into seen, the previous release's own,
// or fails unless what moved beyond baseline is exactly want.
type driftCheck struct {
	want, seen, baseline map[string][]string
	previous             string
}

func (d driftCheck) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	got := driftOf(req.Plan, d.baseline, d.previous)
	if d.seen != nil {
		maps.Copy(d.seen, got)
		return
	}
	resp.Error = sameDrift(got, d.want)
}

func sameDrift(got, want map[string][]string) error {
	if !maps.EqualFunc(got, want, slices.Equal) {
		return fmt.Errorf("a refresh under this build moved %v, and the case allows %v", got, want)
	}
	return nil
}

func TestDriftOfDeletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		before map[string]any
		want   []string
	}{
		{name: "attributes", before: map[string]any{"uid": "old", "state": "active"}, want: []string{"state", "uid"}},
		{name: "attribute free", before: map[string]any{}, want: []string{"(the object)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := &tfjson.Plan{ResourceDrift: []*tfjson.ResourceChange{{
				Address: "k0rdent_kubernetes_cluster.test",
				Change:  &tfjson.Change{Before: tc.before, After: nil},
			}}}
			got := driftOf(plan, nil, "")
			if want := map[string][]string{"k0rdent_kubernetes_cluster.test": tc.want}; !maps.EqualFunc(got, want, slices.Equal) {
				t.Errorf("deletion drift = %v, want %v", got, want)
			}
		})
	}
}

func TestDriftOfDeletionEdges(t *testing.T) {
	t.Parallel()
	plan := func() *tfjson.Plan {
		return &tfjson.Plan{ResourceDrift: []*tfjson.ResourceChange{{
			Address: "k0rdent_kubernetes_cluster.test",
			Change:  &tfjson.Change{Before: map[string]any{"uid": nil}, After: nil},
		}}}
	}
	if got := driftOf(plan(), nil, ""); !slices.Equal(got["k0rdent_kubernetes_cluster.test"], []string{"(the object)"}) {
		t.Errorf("null-only deletion drift = %v, want the object marker", got)
	}
	baseline := map[string][]string{"k0rdent_kubernetes_cluster.test": {"(the object)"}}
	if got := driftOf(plan(), baseline, ""); len(got) != 0 {
		t.Errorf("baseline-filtered deletion drift = %v, want none", got)
	}
}

func TestUpgradeUIDDrift(t *testing.T) {
	t.Parallel()
	tagDigest := strings.Repeat("a", sha256.Size*2)
	emptyDigest := fmt.Sprintf("%x", sha256.Sum256(nil))
	for _, tc := range []struct {
		name, typ, previous string
		before, after       map[string]any
		want                []string
	}{
		{name: "allows a first UID", typ: networkType, previous: "0.1.0", before: map[string]any{}, after: map[string]any{"uid": "live"}},
		{name: "reports a changed UID", typ: networkType, previous: "0.1.0", before: map[string]any{"uid": "old"}, after: map[string]any{"uid": "live"}, want: []string{"uid"}},
		{name: "reports a lost UID", typ: networkType, previous: "0.1.0", before: map[string]any{"uid": "old"}, after: map[string]any{}, want: []string{"uid"}},
		{name: "reports another attribute", typ: networkType, previous: "0.1.0", before: map[string]any{"mtu": 1500}, after: map[string]any{"mtu": 9000, "uid": "live"}, want: []string{"mtu"}},
		{name: "reports another release", typ: networkType, previous: "0.2.0", before: map[string]any{}, after: map[string]any{"uid": "live"}, want: []string{"uid"}},
		{name: "allows a first token digest", typ: networkType, previous: "0.1.0", before: map[string]any{}, after: map[string]any{tokenDigestAttr: strings.Repeat("a", 64)}},
		{name: "reports a changed token digest", typ: networkType, previous: "0.1.0", before: map[string]any{tokenDigestAttr: "old"}, after: map[string]any{tokenDigestAttr: strings.Repeat("a", 64)}, want: []string{tokenDigestAttr}},
		{name: "reports a token digest of another kind", typ: subnetType, previous: "0.1.0", before: map[string]any{}, after: map[string]any{tokenDigestAttr: strings.Repeat("a", 64)}, want: []string{tokenDigestAttr}},
		{name: "reports another type", typ: clusterType, previous: "0.1.0", before: map[string]any{}, after: map[string]any{"uid": "live"}, want: []string{"uid"}},
		{name: "reports an owned digest backfilled from the tag", typ: clusterType, previous: "0.1.0", before: map[string]any{},
			after: map[string]any{ownedTokenDigestAttr: tagDigest, tokenDigestAttr: tagDigest}, want: []string{ownedTokenDigestAttr}},
		{name: "reports an owned digest backfilled without tag ownership", typ: clusterType, previous: "0.1.0", before: map[string]any{},
			after: map[string]any{ownedTokenDigestAttr: emptyDigest, tokenDigestAttr: tagDigest}, want: []string{ownedTokenDigestAttr}},
		{name: "rejects an unrelated backfilled owned digest", typ: clusterType, previous: "0.1.0", before: map[string]any{},
			after: map[string]any{ownedTokenDigestAttr: strings.Repeat("b", sha256.Size*2), tokenDigestAttr: tagDigest}, want: []string{ownedTokenDigestAttr + " (unexpected change)"}},
		{name: "rejects a changed owned digest", typ: clusterType, previous: "0.1.0",
			before: map[string]any{ownedTokenDigestAttr: emptyDigest}, after: map[string]any{ownedTokenDigestAttr: tagDigest, tokenDigestAttr: tagDigest},
			want: []string{ownedTokenDigestAttr + " (unexpected change)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr := tc.typ + ".test"
			want := map[string][]string{}
			if tc.want != nil {
				want[addr] = tc.want
			}
			plan := &tfjson.Plan{ResourceDrift: []*tfjson.ResourceChange{{
				Address: addr, Type: tc.typ, Change: &tfjson.Change{Before: tc.before, After: tc.after},
			}}}
			if err := sameDrift(driftOf(plan, nil, tc.previous), want); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpgradePoolMetadataDrift(t *testing.T) {
	t.Parallel()

	addr := clusterType + ".test"
	labels := map[string]any{"workload": "training"}
	taints := []any{map[string]any{"key": "dedicated", "effect": "NoSchedule"}}
	for _, tc := range []struct {
		name, previous string
		before, after  map[string]any
		extraPool      bool
		baseline, want []string
	}{
		{name: "allows backfill", previous: "0.1.0", after: map[string]any{"labels": labels, "effective_taints": taints}},
		{name: "allows backfill from rc.2", previous: "0.1.0-rc.2", after: map[string]any{"labels": labels, "effective_taints": taints}},
		{name: "allows missing API fields", previous: "0.1.0", after: map[string]any{"labels": labels, "effective_taints": nil}},
		{name: "reports written taints backfilled", previous: "0.1.0", after: map[string]any{"labels": labels, "taints": taints},
			want: []string{`node_pool["workers"].taints`}},
		{name: "reports another release", previous: "0.1.1", after: map[string]any{"labels": labels, "effective_taints": taints},
			want: []string{`node_pool["workers"].effective_taints`, `node_pool["workers"].labels`}},
		{name: "reports count and name", previous: "0.1.0", after: map[string]any{"node_count": 2, "name": "renamed", "labels": labels},
			want: []string{`node_pool["workers"].name`, `node_pool["workers"].node_count`}},
		{name: "reports name beyond count baseline", previous: "0.1.0", after: map[string]any{"node_count": 2, "name": "renamed", "effective_taints": taints},
			baseline: []string{`node_pool["workers"].node_count`}, want: []string{`node_pool["workers"].name`}},
		{name: "reports new pool", previous: "0.1.0", after: map[string]any{"labels": labels}, extraPool: true,
			want: []string{`node_pool["extra"]`}},
		{name: "reports published metadata changing", previous: "0.1.0", before: map[string]any{"labels": labels, "effective_taints": taints},
			after: map[string]any{"labels": map[string]any{"workload": "other"}, "effective_taints": nil},
			want:  []string{`node_pool["workers"].effective_taints`, `node_pool["workers"].labels`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			makePools := func(fields map[string]any) map[string]any {
				workers := map[string]any{"node_count": 1, "name": "workers"}
				maps.Copy(workers, fields)
				return map[string]any{"workers": workers}
			}
			before, after := makePools(tc.before), makePools(tc.after)
			if tc.extraPool {
				after["extra"] = map[string]any{"labels": labels}
			}
			plan := &tfjson.Plan{ResourceDrift: []*tfjson.ResourceChange{{
				Address: addr, Type: clusterType, Change: &tfjson.Change{
					Before: map[string]any{"node_pool": before},
					After:  map[string]any{"node_pool": after, "uid": "live"},
				},
			}}}
			want := map[string][]string{addr: append(tc.want, "uid")}
			if err := sameDrift(driftOf(plan, map[string][]string{addr: tc.baseline}, tc.previous), want); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// driftOf reports refresh changes beyond the previous release's baseline.
func driftOf(p *tfjson.Plan, baseline map[string][]string, previous string) map[string][]string {
	got := map[string][]string{}
	for _, rc := range p.ResourceDrift {
		before, after := asObject(rc.Change.Before), asObject(rc.Change.After)
		var changed []string
		for _, k := range unionKeys(before, after) {
			if reflect.DeepEqual(before[k], after[k]) {
				continue
			}
			if k == "uid" && fillsUID(rc.Type, before, after, previous) || k == tokenDigestAttr && fillsTokenDigest(rc.Type, before, after, previous) {
				continue
			}
			switch {
			case rc.Type == clusterType && k == "node_pool" && before != nil && after != nil:
				changed = append(changed, clusterPoolDrift(before[k], after[k], previous == "0.1.0" || previous == "0.1.0-rc.2")...)
			case k == ownedTokenDigestAttr && !fillsOwnedTokenDigest(before, after):
				changed = append(changed, k+" (unexpected change)")
			default:
				changed = append(changed, k)
			}
		}
		if len(changed) == 0 && after == nil {
			changed = append(changed, "(the object)")
		}
		for _, field := range changed {
			if !slices.Contains(baseline[rc.Address], field) {
				got[rc.Address] = append(got[rc.Address], field)
			}
		}
		slices.Sort(got[rc.Address])
	}
	return got
}

// A legacy row starts with either the digest of its existing provider token
// or the digest of an empty token when it can't claim the live tag.
func fillsOwnedTokenDigest(before, after map[string]any) bool {
	digest, ok := after[ownedTokenDigestAttr].(string)
	live, hasLive := after[tokenDigestAttr].(string)
	return before != nil && before[ownedTokenDigestAttr] == nil &&
		ok && len(digest) == sha256.Size*2 &&
		(hasLive && digest == live || digest == fmt.Sprintf("%x", sha256.Sum256(nil)))
}

// fillsUID is whether a refresh read the UID of an object whose type stored
// none in v0.1.0. A UID that changes or goes away is drift.
func fillsUID(typ string, before, after map[string]any, previous string) bool {
	added := []string{networkType, subnetType, securityGroupType, peeringType, fileStoreType, projectType, vpcBindingType}
	uid, ok := after["uid"].(string)
	return ok && uid != "" && previous == "0.1.0" && slices.Contains(added, typ) && before != nil && before["uid"] == nil
}

func clusterPoolDrift(before, after any, allowBackfill bool) []string {
	oldPools, newPools := asObject(before), asObject(after)
	if oldPools == nil || newPools == nil {
		return []string{"node_pool"}
	}
	var changed []string
	for _, id := range unionKeys(oldPools, newPools) {
		pool := fmt.Sprintf("node_pool[%q]", id)
		oldPool, hadPool := oldPools[id]
		newPool, hasPool := newPools[id]
		if hadPool && hasPool && reflect.DeepEqual(oldPool, newPool) {
			continue
		}
		old, live := asObject(oldPool), asObject(newPool)
		if old == nil || live == nil {
			changed = append(changed, pool)
			continue
		}
		for _, field := range unionKeys(old, live) {
			// v0.1.0 never stored these computed fields. An API may omit either.
			// `taints` holds only what a configuration writes, so it isn't one.
			if allowBackfill && old[field] == nil && (field == "labels" || field == "effective_taints") {
				continue
			}
			if !reflect.DeepEqual(old[field], live[field]) {
				changed = append(changed, pool+"."+field)
			}
		}
	}
	return changed
}

func asObject(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

// oldState records the types in the previous release's state, and fails where
// `show -json` under this build would, unless that's accepted: a stored
// schema version this build doesn't have, or an attribute its schema lacks.
type oldState struct {
	covered  map[string]bool
	mu       *sync.Mutex
	accepted bool
}

func (o oldState) CheckState(ctx context.Context, req statecheck.CheckStateRequest, resp *statecheck.CheckStateResponse) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var found []string
	if err := o.unreadable(ctx, req); err != nil {
		found = []string{findingShow + ": " + err.Error()}
		if o.accepted {
			return
		}
	}
	var want []string
	if o.accepted {
		want = []string{findingShow}
	}
	resp.Error = sameFindings("the previous release's state", found, want)
}

func (o oldState) unreadable(ctx context.Context, req statecheck.CheckStateRequest) error {
	schemas := map[string]fwresource.SchemaResponse{}
	for _, newResource := range provider.New("acc")().Resources(ctx) {
		r := newResource()
		var meta fwresource.MetadataResponse
		r.Metadata(ctx, fwresource.MetadataRequest{ProviderTypeName: provider.ProviderTypeName}, &meta)
		var s fwresource.SchemaResponse
		r.Schema(ctx, fwresource.SchemaRequest{}, &s)
		schemas[meta.TypeName] = s
	}
	var errs []string
	for _, r := range req.State.Values.RootModule.Resources {
		if r.Mode != "managed" || !strings.HasSuffix(r.ProviderName, "/"+provider.ProviderTypeName) {
			continue
		}
		o.covered[r.Type] = true
		s, ok := schemas[r.Type]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s is in the previous release's state, and this build has no %s", r.Address, r.Type))
			continue
		}
		if uint64(s.Schema.GetVersion()) != r.SchemaVersion {
			errs = append(errs, fmt.Sprintf("%s is stored at schema version %d, and this build's is %d", r.Address, r.SchemaVersion, s.Schema.GetVersion()))
			continue
		}
		raw, err := json.Marshal(r.AttributeValues)
		if err == nil {
			_, err = tfprotov6.RawState{JSON: raw}.Unmarshal(s.Schema.Type().TerraformType(ctx))
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s from the previous release doesn't decode under this build's schema: %v", r.Address, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, ", "))
	}
	return nil
}

// An accepted finding has to happen, an unaccepted one fails, and an entry
// for a release other than the one upgraded from fails.
func TestUpgradeFindingsMatchWhatTheCaseAccepts(t *testing.T) {
	t.Parallel()
	accept := []accepted{{from: "0.1.0", finding: "terraform_data.this update", reason: "renamed in place"}}
	found, err := acceptedFor(accept, "0.1.0", false)
	if err != nil || !slices.Equal(found, []string{"terraform_data.this update"}) {
		t.Fatalf("got %q %v", found, err)
	}
	if err := sameFindings("plan", []string{"terraform_data.this update"}, found); err != nil {
		t.Errorf("the accepted change failed: %v", err)
	}
	if err := sameFindings("plan", nil, found); err == nil {
		t.Error("an accepted change that didn't happen passed")
	}
	if err := sameFindings("plan", []string{"terraform_data.this update", "terraform_data.other delete+create"}, found); err == nil {
		t.Error("an unaccepted change passed")
	}
	if _, err := acceptedFor(accept, "0.2.0", false); err == nil {
		t.Error("an entry for another release passed")
	}
	if found, err := acceptedFor(accept, "0.1.0-rc.2", true); err != nil || len(found) != 0 {
		t.Errorf("with PREVIOUS choosing another release, got %q %v, want the entry left out", found, err)
	}
	if _, err := acceptedFor([]accepted{{from: "0.1.0", finding: findingPlan}}, "0.1.0", false); err == nil {
		t.Error("an entry without a reason passed")
	}
}

// fillsTokenDigest reports whether a v0.1.0 row for a cluster, network, or
// security group gained a digest of the expected length during refresh.
func fillsTokenDigest(typ string, before, after map[string]any, previous string) bool {
	added := []string{clusterType, networkType, securityGroupType}
	digest, ok := after[tokenDigestAttr].(string)
	return ok && len(digest) == sha256.Size*2 && previous == "0.1.0" && slices.Contains(added, typ) && before != nil && before[tokenDigestAttr] == nil
}
