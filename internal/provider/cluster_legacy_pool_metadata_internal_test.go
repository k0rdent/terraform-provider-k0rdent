package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const legacyPoolEndpoint = "https://cluster.example:6443"

func TestLegacyPoolMetadataSurvivesRefusedApplyAndPublishesOnUpgrade(t *testing.T) {
	api := &upgradeAPI{
		bound: 1, state: "active", workers: 0,
		bounds: map[int][2]int{1: {0, 2}, 2: {0, 2}},
		decorateRead: func(bound int, body map[string]any) {
			body["displayName"] = "old"
			body["selfLink"] = identityPath
			legacyPoolReply(verRef(bound), 0, fmt.Sprintf("version-%d", bound))(body)
		},
	}
	var writes []string
	handler := api.handler(t)
	p := &ownedVPCWaitProvider{
		t:          t,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				writes = append(writes, req.Method+" "+req.URL.Path)
			}
			handler.ServeHTTP(w, req)
		}),
	}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), nameClusterType: str(verRef(1)), nameDisplayName: str("old"), nameNodePool: workersValue(1),
	}, map[string]string{"update": "5s"}, p)
	prior := legacyPoolRow(t, run, verRef(1), 0)
	// The old configuration already used this timeout.
	prior = withValues(t, prior, map[string]tftypes.Value{nameTimeouts: recoveryValue(t, run.config, nameTimeouts)})
	refreshed, private := run.read(prior, legacyUID(t, identityHeld))
	assertLegacyPoolState(t, refreshed, private, verRef(1), 0, "version-1", false)
	scaleConfig := run.config.Copy()
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: workersValue(0)})
	assertLegacyPoolNoChange(t, run, refreshed, private)
	run.config = scaleConfig

	plan := run.plan(refreshed, private)
	if len(plan.replace) != 0 {
		t.Fatalf("want an in-place plan, got replacements %v", plan.replace)
	}
	// The platform refuses the scale the plan allowed.
	api.bounds[1] = [2]int{0, 0}
	refused := run.apply(t.Context(), refreshed, plan)
	if errors := diagnosticErrors(refused.diags); len(errors) != 1 || !strings.Contains(errors[0], "Could not scale the cluster") {
		t.Fatalf("want the platform's scale refusal, got %s", protoDiagText(refused.diags))
	}
	if !slices.Equal(writes, []string{scaleWrite}) {
		t.Fatalf("the refused update sent %v, want one scale request", writes)
	}
	writes = nil
	api.bounds[1] = [2]int{0, 2}
	assertLegacyPoolState(t, refused.state, refused.private, verRef(1), 0, "version-1", false)
	refreshed, private = run.read(refused.state, refused.private)
	assertLegacyPoolState(t, refreshed, private, verRef(1), 0, "version-1", false)

	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameClusterType: str(verRef(2)), nameNodePool: workersValue(0),
	})
	plan = run.plan(refreshed, private)
	if len(plan.replace) != 0 {
		t.Fatalf("the ClusterType upgrade plans replacements: %v", plan.replace)
	}
	upgraded := run.apply(t.Context(), refreshed, plan)
	if errors := diagnosticErrors(upgraded.diags); len(errors) != 0 {
		t.Fatalf("upgrading the ClusterType: %s", protoDiagText(upgraded.diags))
	}
	if !slices.Equal(writes, []string{"POST " + identityPath + "/upgrade"}) {
		t.Fatalf("upgrade sent %v, want one upgrade request", writes)
	}
	conforms(t, plan.state, upgraded.state)
	// This API changes the pool's sets on an upgrade, as versions before
	// v1.3.2-rc.2 did. The apply records the planned sets, and the next
	// refresh the platform's.
	assertLegacyPoolState(t, upgraded.state, upgraded.private, verRef(2), 0, "version-1", false)
	refreshed, private = run.read(upgraded.state, upgraded.private)
	assertLegacyPoolState(t, refreshed, private, verRef(2), 0, "version-2", false)
	assertLegacyPoolNoChange(t, run, refreshed, private)
}

func TestLegacyPoolMetadataRefreshReportsAPIValues(t *testing.T) {
	const pinned = "/v1/regions/test/compute/cluster-types/test/versions/1"
	const absolute = "https://platform.example" + pinned
	for _, tc := range []struct {
		name     string
		bindings []string
		metadata []string
	}{
		{"sparse first", []string{pinned, pinned}, []string{"", "live"}},
		{"sparse later", []string{pinned, pinned, pinned}, []string{"live", "", "live"}},
		{"relative and absolute", []string{absolute, pinned}, []string{"live", "live"}},
		{"same binding changes", []string{pinned, pinned}, []string{"original", "changed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &keptPlatform{}
			for i, binding := range tc.bindings {
				p.reads = append(p.reads, legacyPoolReply(binding, i+1, tc.metadata[i]))
			}
			run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, nil, nil)
			state, private := legacyPoolRow(t, run, pinned, 1), legacyUID(t, identityHeld)
			for i, binding := range tc.bindings {
				state, private = run.read(state, private)
				assertLegacyPoolState(t, state, private, binding, i+1, tc.metadata[i], false)
			}
			if writes := p.sent(); len(writes) != 0 {
				t.Fatalf("refresh sent %v, want zero writes", writes)
			}
		})
	}
}

func TestLegacyPoolMetadataRefreshReportsChangedBinding(t *testing.T) {
	const head = "/v1/regions/test/compute/cluster-types/test"
	const pinned = head + "/versions/1"
	for _, binding := range []string{head, pinned} {
		t.Run(binding, func(t *testing.T) {
			const next = head + "/versions/2"
			p := &keptPlatform{reads: []func(map[string]any){legacyPoolReply(binding, 1, "old"), legacyPoolReply(next, 2, "new")}}
			run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, nil, nil)
			state, private := run.read(legacyPoolRow(t, run, binding, 1), legacyUID(t, identityHeld))
			assertLegacyPoolState(t, state, private, binding, 1, "old", false)
			state, private = run.read(state, private)
			assertLegacyPoolState(t, state, private, next, 2, "new", false)
		})
	}
}

func TestFreshClusterImportRecordsPoolMetadataAndRefreshReportsDrift(t *testing.T) {
	const binding = "/v1/regions/test/compute/cluster-types/test"
	p := &keptPlatform{reads: []func(map[string]any){
		legacyPoolReply(binding, 1, "original"), // The import's identity read.
		legacyPoolReply(binding, 1, "original"),
		legacyPoolReply(binding, 1, "changed"),
	}}
	run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, nil, nil)
	state, private := importProtocolCluster(t, run, "test/test/c1")
	assertLegacyPoolState(t, state, private, binding, 1, "original", false)
	state, private = run.read(state, private)
	assertLegacyPoolState(t, state, private, binding, 1, "changed", false)
	if writes := p.sent(); len(writes) != 0 {
		t.Fatalf("import and refresh sent %v, want zero writes", writes)
	}
}

func legacyPoolReply(binding string, count int, metadata string) func(map[string]any) {
	return func(body map[string]any) {
		body["clusterType"] = binding
		body["controlPlane"] = map[string]any{"endpoint": map[string]any{"url": legacyPoolEndpoint}}
		pool := map[string]any{"id": "workers", "nodeCount": count}
		if metadata != "" {
			pool["labels"] = map[string]string{"workload": metadata}
			pool["taints"] = []map[string]string{{"key": "dedicated", "value": metadata, "effect": "NoSchedule"}}
		}
		body["nodePools"] = []any{pool}
		body["nodeCount"] = count
	}
}

func legacyPoolRow(t *testing.T, run *protocolRun, binding string, count int) tftypes.Value {
	t.Helper()
	// v0.1.0 used schema version 6 and stored the UID separately.
	raw := fmt.Appendf(nil, `{
		"id":"c1","region":"test","project":"test","display_name":"old","state":"active",
		"cluster_type":%q,"cluster_type_resolved":%q,"node_pool":{"workers":{"node_count":%d}},"node_count":%d
	}`, binding, binding, count, count)
	state, diags := upgradeThroughProtocol(t, run.ps, run.typeName, 6, raw)
	if errors := diagnosticErrors(diags); len(errors) != 0 {
		t.Fatalf("reading v0.1.0 state: %s", protoDiagText(diags))
	}
	return state
}

func assertLegacyPoolState(t *testing.T, state tftypes.Value, private []byte, binding string, count int, metadata string, deferred bool) {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	pool := clusterPoolTFType()
	workers := clusterPoolTFValue(count)
	if metadata != "" {
		labels := tftypes.NewValue(pool.AttributeTypes[nameLabels], map[string]tftypes.Value{"workload": str(metadata)})
		taintsType, ok := pool.AttributeTypes[nameTaints].(tftypes.List)
		if !ok {
			t.Fatal("expected a list of taints")
		}
		taint := tftypes.NewValue(taintsType.ElementType, map[string]tftypes.Value{
			"key": str("dedicated"), "value": str(metadata), "effect": str("NoSchedule"),
		})
		workers = withValues(t, workers, map[string]tftypes.Value{
			nameLabels: labels, nameEffectiveTaints: tftypes.NewValue(taintsType, []tftypes.Value{taint}),
		})
	}
	for name, want := range map[string]tftypes.Value{
		"uid": str(identityHeld), "cluster_type_resolved": str(binding), nameAPIEndpoint: str(legacyPoolEndpoint),
		nameNodeCount: tftypes.NewValue(tftypes.Number, count),
		nameNodePool:  tftypes.NewValue(tftypes.Map{ElementType: pool}, map[string]tftypes.Value{"workers": workers}),
	} {
		if got := attrs[name]; !got.Equal(want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if uid := protocolPrivateUID(t, private); uid != identityHeld {
		t.Errorf("private UID = %q, want %q", uid, identityHeld)
	}
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatal(err)
	}
	got, exists := keys["deferred_pool_metadata"]
	if exists != deferred || deferred && string(got) != "true" {
		t.Errorf("private deferral marker = %q (present %t), want true marker present = %t", got, exists, deferred)
	}
}

func assertLegacyPoolNoChange(t *testing.T, run *protocolRun, state tftypes.Value, private []byte) {
	t.Helper()
	// Merge the configured count and prior computed fields within the workers pool.
	proposed := run.proposed(state)
	pools := recoveryValue(t, proposed, nameNodePool)
	priorPools := recoveryValue(t, state, nameNodePool)
	workers := proposedValue(t, recoveryValue(t, pools, "workers"), recoveryValue(t, priorPools, "workers"))
	proposed = withValues(t, proposed, map[string]tftypes.Value{
		nameNodePool: withValues(t, pools, map[string]tftypes.Value{"workers": workers}),
	})
	if run.planned {
		run.configure()
	}
	run.planned = true
	plan, err := run.ps.PlanResourceChange(t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: run.typeName, PriorState: run.dynamic(state), ProposedNewState: run.dynamic(proposed),
		Config: run.dynamic(run.config), PriorPrivate: private,
	})
	if err != nil {
		t.Fatal(err)
	}
	if errors := diagnosticErrors(plan.Diagnostics); len(errors) != 0 || len(plan.RequiresReplace) != 0 {
		t.Fatalf("unchanged config planned replacements %v or errors: %s", plan.RequiresReplace, protoDiagText(plan.Diagnostics))
	}
	if planned := run.value(plan.PlannedState); !planned.Equal(state) {
		diffs, err := state.Diff(planned)
		if err != nil {
			t.Fatalf("comparing refreshed state with the plan: %v", err)
		}
		t.Fatalf("unchanged config changed refreshed state: %v", diffs)
	}
}
