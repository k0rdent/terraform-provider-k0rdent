package provider

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A create that names a ClusterType without a version binds to whichever
// version is the head when the platform takes it, whose pools may have other
// sets than the one the plan read. Its labels and effective_taints plan
// unknown, whatever the head read answered, and the apply records the bound
// version's.
func TestClusterCreateUnpinnedPoolMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, body, api string
		status          int
	}{
		{"head advances with stable metadata", "", "", http.StatusOK},
		{"head advances after an empty catalog", emptyHeadCatalog, "v1.3.2-rc.2", http.StatusOK},
		{"empty metadata", `{"nodePools":[{"id":"workers","labels":null,"taints":[]}]}`, "", http.StatusOK},
		{"missing pool", `{"nodePools":[{"id":"other"}]}`, "", http.StatusOK},
		{"older reply missing labels", `{"nodePools":[{"id":"workers","taints":[]}]}`, "", http.StatusOK},
		{"older reply missing taints", `{"nodePools":[{"id":"workers","labels":{}}]}`, "", http.StatusOK},
		{"unreadable reply", `{"nodePools":[{"id":"workers","labels":123}]}`, "", http.StatusOK},
		{"forbidden", `{}`, "", http.StatusForbidden},
		{"not found", `{}`, "", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkUnpinnedPoolMetadata(t, tc.status, tc.body, tc.api)
		})
	}
}

// emptyHeadCatalog is a head whose pool has no labels or taints.
const emptyHeadCatalog = `{"nodePools":[{"id":"workers","labels":null}]}`

func checkUnpinnedPoolMetadata(t *testing.T, status int, body, api string) {
	t.Helper()
	url, checkPlan, checkApply := changingHeadServer(t, status, body)
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[nameClusterType] = str(upgradeTypeRef)
	set[nameNodePool] = workersValue(1)
	run := newProtocolRun(t, url, clusterResourceSuffix, set, nil)
	if api != "" {
		p := &ownedVPCWaitProvider{t: t, aiProvider: &aiProvider{version: "test",
			lookupEnv: envMap(saEnv(map[string]string{EnvVar(envAPIVersion): api}))}}
		run = newProtocolRunWithProvider(t, url, clusterResourceSuffix, set, nil, p)
	}
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	checkPlan()
	checkUnresolvedClusterVersion(t, plan.state)
	checkSparseWorkerMetadata(t, plan.state, []string{nameLabels, nameEffectiveTaints})
	got := run.apply(t.Context(), null, plan)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatalf("unpinned apply failed: %v", errs)
	}
	checkApply()
	if v := recoveryValue(t, got.state, "cluster_type_resolved"); !v.Equal(str(verRef(2))) {
		t.Errorf("created binding = %s, want version 2", v)
	}
	conforms(t, plan.state, got.state)
	if createdWithMetadata(body) {
		checkPlannedWorkerMetadata(t, got.state)
	}
}

// createdWithMetadata reports a head fixture whose created cluster's pool
// has labels and taints.
func createdWithMetadata(body string) bool {
	return body == "" || body == emptyHeadCatalog
}

func checkUnresolvedClusterVersion(t *testing.T, plan tftypes.Value) {
	t.Helper()
	for _, field := range []string{"cluster_type_resolved", nameKubernetesVersion} {
		if v := recoveryValue(t, plan, field); v.IsKnown() {
			t.Errorf("planned %s = %s before the platform chose a version", field, v)
		}
	}
}

func checkSparseWorkerMetadata(t *testing.T, plan tftypes.Value, unknown []string) {
	t.Helper()
	workers := recoveryValue(t, recoveryValue(t, plan, nameNodePool), "workers")
	for _, field := range []string{nameLabels, nameEffectiveTaints} {
		wantUnknown := slices.Contains(unknown, field)
		v := recoveryValue(t, workers, field)
		if wantUnknown && v.IsKnown() || !wantUnknown && !v.IsNull() {
			t.Errorf("planned %s = %s, want unknown %t and null otherwise", field, v, wantUnknown)
		}
	}
}

func changingHeadServer(t *testing.T, status int, body string) (url string, checkPlan, checkApply func()) {
	t.Helper()
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "active"
	metadata := ""
	if createdWithMetadata(body) {
		metadata = "training"
	}
	legacyPoolReply(verRef(2), 1, metadata)(platform.body)
	next := platform.handler()
	var reads, writes, readbacks atomic.Int32
	server := claimAccessCase{}.server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == upgradeTypeRef:
			reads.Add(1)
			writeHeadFixture(t, w, status, body)
			return
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/clusters/c1") && writes.Load() > 0:
			readbacks.Add(1)
		case r.Method != http.MethodGet && !strings.HasSuffix(r.URL.Path, "/auth/token"):
			writes.Add(1)
		}
		next.ServeHTTP(w, r)
	}))

	return server.URL, func() {
			t.Helper()
			if reads.Load() != 1 || writes.Load() != 0 {
				t.Errorf("plan made %d head reads and %d writes, want one head read and no writes", reads.Load(), writes.Load())
			}
		}, func() {
			t.Helper()
			if reads.Load() != 1 {
				t.Error("apply repeated the plan's head read")
			}
			checkHeadCreate(t, platform.sent(http.MethodPost, "/clusters"), writes.Load(), readbacks.Load())
		}
}

func writeHeadFixture(t *testing.T, w http.ResponseWriter, status int, body string) {
	t.Helper()
	if body == "" {
		writePinnedPoolVersion(w, 1)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(body)); err != nil {
		t.Error(err)
	}
}

func checkHeadPlan(t *testing.T, reads, writes int32) {
	t.Helper()
	if reads != 0 || writes != 0 {
		t.Fatalf("plan read the head %d times and sent %d writes", reads, writes)
	}
}

func checkHeadCreate(t *testing.T, posts int, writes, readbacks int32) {
	t.Helper()
	if posts != 1 || writes != 1 || readbacks == 0 {
		t.Fatalf("got %d creates, %d writes and %d readbacks, want one create and a readback", posts, writes, readbacks)
	}
}

func TestClusterCreateUnknownAccessInputsStayUnknown(t *testing.T) {
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[nameSecurityGroups] = unknownList()
	set[nameStorageCeiling] = tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	run := newProtocolRun(t, hardwarePlatform(t, "cluster").serve().URL, clusterResourceSuffix, set, nil)
	plan := run.plan(tftypes.NewValue(run.obj, nil), nil)
	for _, field := range []string{nameSecurityGroups, nameStorageCeiling} {
		if v := recoveryValue(t, plan.state, field); v.IsKnown() {
			t.Errorf("planned %s = %s, want the unknown configured value", field, v)
		}
	}
}
