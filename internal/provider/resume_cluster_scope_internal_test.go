package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Only the returned link varies. The request path and cluster UID stay fixed.
func TestUnmarkedFailedClusterWaitSelfLink(t *testing.T) {
	for _, tc := range []struct{ name, link string }{
		{"stable", identityPath},
		{"changed", "https://example.org" + identityPath},
		{"missing", ""},
		{"invalid", identityPath + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := func(body map[string]any) { body["state"] = failedState }
			p := &keptPlatform{reads: []func(map[string]any){failed}}
			run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, map[string]tftypes.Value{
				"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
				"display_name": str("old"), "node_pool": workersValue(1), onFailedAttribute: str(failedWaits),
			}, map[string]string{"create": "5s", "update": "5s", "delete": "5s"})
			refreshed, plan := planFailedClusterWait(t, run)
			before := settleClusterWait(p, tc.link, failed)
			got := run.apply(t.Context(), refreshed, plan)
			p.mu.Lock()
			reads := p.gets - before
			p.mu.Unlock()
			if tc.name == "invalid" {
				checkInvalidClusterRoute(t, got, reads, p.sent())
				return
			}
			if reads != 3 || len(p.sent()) != 0 {
				t.Fatalf("apply reads %d, cluster writes %v", reads, p.sent())
			}
			checkClusterWaitLink(t, got, tc.link)

		})
	}
}

// The apply stops at the resource's own timeouts, so the plan can't promise
// the whole two minute window when one of them is shorter.
func TestFailedClusterPlanWarnsWithTheShortestWait(t *testing.T) {
	for _, tc := range []struct {
		name             string
		timeouts         map[string]string
		operationTimeout string
		unfinished       bool
		want             string
	}{
		{name: "defaults", want: "2m"},
		{name: "longer timeouts", timeouts: map[string]string{"create": "5m", "update": "3m"}, want: "2m"},
		{name: "short update", timeouts: map[string]string{"create": "5m", "update": "4s"}, want: "4s"},
		{name: "short create", timeouts: map[string]string{"create": "3s", "update": "5m"}, want: "3s"},
		{name: "short operation_timeout", operationTimeout: "90s", want: "1m30s"},
		{name: "unfinished create ignores the update timeout", timeouts: map[string]string{"create": "7s", "update": "4s"}, unfinished: true, want: "7s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &keptPlatform{reads: []func(map[string]any){func(body map[string]any) { body["state"] = failedState }}}
			settings := map[string]string{}
			if tc.operationTimeout != "" {
				settings[EnvVar(envOperationTimeout)] = tc.operationTimeout
			}
			run := newProtocolRunWithProvider(t, p.server(t).URL, clusterResourceSuffix, map[string]tftypes.Value{
				"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
				"display_name": str("old"), "node_pool": workersValue(1),
			}, tc.timeouts, &aiProvider{version: "test", lookupEnv: envMap(saEnv(settings))})
			prior, raw := failedClusterPrior(t, run)
			refreshed, private := run.read(prior, raw)
			if tc.unfinished {
				private = withCreateRecord(t, private, createRecord{UID: identityHeld, Execution: "create-1", TokenSent: true})
			}
			warnings := strings.Join(run.plan(refreshed, private).warnings, "\n")
			if want := "`terraform apply` waits up to " + tc.want + " for it to recover."; !strings.Contains(warnings, want) {
				t.Errorf("want %q in the plan's warnings:\n%s", want, warnings)
			}
		})
	}
}

func withCreateRecord(t *testing.T, private []byte, record createRecord) []byte {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	keys[createRecordKey.name] = raw
	private, err = json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	return private
}

func requireNoPendingClusterCreate(t *testing.T, data []byte) {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	var record createRecord
	if b := keys["cluster_create"]; len(b) > 0 {
		if err := json.Unmarshal(b, &record); err != nil {
			t.Fatal(err)
		}
	}
	if r3Marker(t, data) || record.pending() || record.failed() {
		t.Fatal("unexpected create recovery marker")
	}
}

func checkClusterWaitLink(t *testing.T, got applied, link string) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	if link == identityPath {
		if len(errs) != 0 {
			t.Fatalf("stable link: %v", errs)
		}
	} else if len(errs) != 1 || !strings.HasPrefix(errs[0], "The planned self_link changed while waiting: ") || !strings.Contains(errs[0], "Plan again") {
		t.Fatalf("expected a replan diagnostic after the link changed, got %v", errs)
	}
	want := str(link)
	if link == "" {
		want = tftypes.NewValue(tftypes.String, nil)
	}
	if protoStateOf(t, got.state) != "active" || !recoveryValue(t, got.state, "uid").Equal(str(identityHeld)) || !recoveryValue(t, got.state, nameSelfLink).Equal(want) || r3Marker(t, got.private) {
		t.Fatal("apply must return the confirmed active cluster, same UID and current link without a create marker")
	}
}

func failedClusterPrior(t *testing.T, run *protocolRun) (tftypes.Value, []byte) {
	t.Helper()
	var config map[string]tftypes.Value
	if err := run.config.As(&config); err != nil {
		t.Fatal(err)
	}
	prior := tftypes.NewValue(run.obj, with(config, map[string]tftypes.Value{
		"region": str("test"), "project": str("test"), "uid": str(identityHeld), "state": str(failedState),
	}))
	uid, err := json.Marshal(identityHeld)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string][]byte{"uid": uid})
	if err != nil {
		t.Fatal(err)
	}
	return prior, raw
}
func planFailedClusterWait(t *testing.T, run *protocolRun) (tftypes.Value, protoPlan) {
	t.Helper()
	prior, raw := failedClusterPrior(t, run)
	refreshed, private := run.read(prior, raw)
	if protoStateOf(t, refreshed) != failedState || !recoveryValue(t, refreshed, nameSelfLink).Equal(str(identityPath)) {
		t.Fatal("refresh must report the failed cluster with its original link")
	}
	plan := run.plan(refreshed, private)
	requireNoPendingClusterCreate(t, private)
	requireNoPendingClusterCreate(t, plan.private)
	if len(plan.replace) != 0 || recoveryValue(t, plan.state, "state").IsKnown() || !onlyResume(plan.state, refreshed) {
		t.Fatal("expected an in-place wait without edits")
	}
	if link := recoveryValue(t, plan.state, nameSelfLink); !link.Equal(str(identityPath)) {
		t.Fatalf("expected the refreshed link in the plan, got %s", link)
	}
	return refreshed, plan
}

func checkInvalidClusterRoute(t *testing.T, got applied, reads int, writes []string) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	if reads != 2 || len(writes) != 0 || len(errs) != 1 || !strings.Contains(errs[0], "the selfLink does not match the requested resource path") {
		t.Fatalf("invalid route produced %d reads, writes %v and errors %v", reads, writes, errs)
	}
}

func settleClusterWait(p *keptPlatform, link string, failed func(map[string]any)) int {
	// Keep the first apply read failed, then settle for polling and confirmation.
	p.mu.Lock()
	before := p.gets
	p.reads = []func(map[string]any){func(body map[string]any) {
		if p.gets <= before+1 {
			failed(body)
			return
		}
		if link == "" {
			delete(body, "selfLink")
		} else {
			body["selfLink"] = link
		}
	}}
	p.mu.Unlock()
	return before
}
