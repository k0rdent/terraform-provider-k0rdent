package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterCreatePinnedPoolMetadata(t *testing.T) {
	for _, tc := range []struct {
		name        string
		head        int
		unavailable bool
	}{
		{"unchanged head", 1, false},
		{"head advances after plan", 2, false},
		{"version unavailable during planning", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &pinnedPoolFixture{head: tc.head, unavailable: tc.unavailable}
			url := fixture.server(t)
			k := pendingKinds()["cluster"]
			set := k.plan(t, k.build(&Meta{}))
			set[nameClusterType] = str(verRef(1))
			set[nameNodePool] = workersValue(1)
			run := newProtocolRun(t, url, clusterResourceSuffix, set, nil)
			null := tftypes.NewValue(run.obj, nil)
			fixture.plan(t, run, null)
			run = newProtocolRun(t, url, clusterResourceSuffix, set, nil)
			plan := fixture.plan(t, run, null)
			fixture.applying.Store(true)
			got := run.apply(t.Context(), null, plan)
			if errs := diagnosticErrors(got.diags); len(errs) > 0 {
				t.Fatalf("pinned create failed: %v", errs)
			}
			checkHeadCreate(t, fixture.platform.sent(http.MethodPost, "/clusters"), fixture.writes.Load(), fixture.readbacks.Load())
			if fixture.headReads.Load() != 0 {
				t.Error("apply consulted the current head for a pinned cluster")
			}
			if got.state.IsNull() {
				t.Fatal("create returned no state")
			}
			assertLegacyPoolState(t, got.state, got.private, verRef(1), 1, "training", false)
			conforms(t, plan.state, got.state)
			fixture.checkTypeChangeGuard(t, run, got)
		})
	}
}

func TestClusterCreatePoolMetadataRetriesAfter503(t *testing.T) {
	fixture := &pinnedPoolFixture{failFirstPin: true}
	url := fixture.server(t)
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[nameClusterType] = str(verRef(1))
	set[nameNodePool] = workersValue(1)
	run := newProtocolRun(t, url, clusterResourceSuffix, set, nil)
	null := tftypes.NewValue(run.obj, nil)

	first := run.plan(null, nil)
	checkSparseWorkerMetadata(t, first.state, []string{nameLabels, nameEffectiveTaints})
	if reads := fixture.pinReads.Load(); reads != 1 {
		t.Errorf("first plan made %d catalog reads, want 1", reads)
	}
	// Two more clusters in the same plan share the catalog read that works.
	for _, project := range []string{"second", "third"} {
		run.config = withValues(t, run.config, map[string]tftypes.Value{"project": str(project)})
		beside, errs := run.tryPlanBeside(null, nil)
		if len(errs) != 0 {
			t.Fatal(errs)
		}
		checkPlannedWorkerMetadata(t, beside.state)
	}
	if reads := fixture.pinReads.Load(); reads != 2 {
		t.Errorf("plans made %d catalog reads, want 2 (one failed read and one cached success)", reads)
	}
	checkHeadPlan(t, fixture.headReads.Load(), fixture.writes.Load())
}

const pinnedMetadataReplacementType = "/v1/regions/test/compute/cluster-types/cpu"

func (f *pinnedPoolFixture) checkTypeChangeGuard(t *testing.T, run *protocolRun, current applied) {
	t.Helper()
	f.applying.Store(false)
	pins, heads, writes := f.pinReads.Load(), f.headReads.Load(), f.writes.Load()
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameClusterType: str(pinnedMetadataReplacementType),
	})
	_, errs := run.tryPlan(current.state, current.private)
	if len(errs) != 1 {
		t.Fatalf("type change produced %d errors, want one refusal: %v", len(errs), errs)
	}
	containsAll(t, "type change refusal", errs[0], "Changing `cluster_type` would replace this cluster", "allow_replace")
	if f.replacementReads.Load() != 0 {
		t.Error("a refused replacement read the destination catalog")
	}

	run.config = withValues(t, run.config, map[string]tftypes.Value{
		allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true),
	})
	allowed := run.plan(current.state, current.private)
	want := tftypes.NewAttributePath().WithAttributeName(nameClusterType)
	if len(allowed.replace) != 1 || !allowed.replace[0].Equal(want) {
		t.Errorf("opted-in type change replaces %v, want only %s", allowed.replace, want)
	}
	if f.pinReads.Load() != pins || f.headReads.Load() != heads || f.writes.Load() != writes {
		t.Error("type-change planning read the old catalog or sent a write")
	}
	if got := f.replacementReads.Load(); got != 1 {
		t.Errorf("opted-in replacement read the destination catalog %d times, want 1", got)
	}
}

// A consumer can read the workload and scheduling constraint before apply.
func checkPlannedWorkerMetadata(t *testing.T, state tftypes.Value) {
	t.Helper()
	workers := recoveryValue(t, recoveryValue(t, state, nameNodePool), "workers")
	labels := recoveryValue(t, workers, nameLabels)
	want := tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{"workload": str("training")})
	if !labels.Equal(want) {
		t.Errorf("planned labels = %s, want %s", labels, want)
	}
	var taints []tftypes.Value
	if err := recoveryValue(t, workers, nameEffectiveTaints).As(&taints); err != nil {
		t.Fatalf("reading planned taints: %v", err)
	}
	if len(taints) != 1 {
		t.Fatalf("got %d planned taints, want one", len(taints))
	}
	for field, value := range map[string]string{"key": "dedicated", "value": "training", "effect": "NoSchedule"} {
		if got := recoveryValue(t, taints[0], field); !got.Equal(str(value)) {
			t.Errorf("planned taint %s = %s, want %q", field, got, value)
		}
	}
}

type pinnedPoolFixture struct {
	head                                  int
	unavailable                           bool
	failFirstPin                          bool
	platform                              *slowPlatform
	applying                              atomic.Bool
	pinReads, headReads, replacementReads atomic.Int32
	writes, readbacks                     atomic.Int32
}

func (f *pinnedPoolFixture) plan(t *testing.T, run *protocolRun, null tftypes.Value) protoPlan {
	t.Helper()
	before := f.pinReads.Load()
	plan := run.plan(null, nil)
	checkHeadPlan(t, f.headReads.Load(), f.writes.Load())
	if got := f.pinReads.Load() - before; got != 1 {
		t.Fatalf("plan read the pinned version %d times, want once", got)
	}
	if f.unavailable {
		assertWorkerMetadataUnknown(t, plan.state)
	} else {
		checkPlannedWorkerMetadata(t, plan.state)
	}
	return plan
}

func (f *pinnedPoolFixture) server(t *testing.T) string {
	t.Helper()
	f.platform = hardwarePlatform(t, "cluster")
	f.platform.createState = "active"
	f.platform.body["uid"] = identityHeld
	legacyPoolReply(verRef(1), 1, "training")(f.platform.body)
	next := f.platform.handler()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+verRef(1), f.servePin)
	mux.HandleFunc("GET "+upgradeTypeRef, f.serveHead)
	mux.HandleFunc("GET "+pinnedMetadataReplacementType, func(w http.ResponseWriter, _ *http.Request) {
		f.replacementReads.Add(1)
		writeJSON(w, map[string]any{
			"id": "cpu", "status": "available", "version": 1,
			"nodePools": []any{map[string]any{"id": "workers", "nodeCountMin": 1}},
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/cluster-types/"):
			t.Errorf("unexpected catalog read: %s", r.URL.Path)
		case r.Method == http.MethodGet:
			if strings.HasSuffix(r.URL.Path, "/clusters/c1") && f.platform.sent(http.MethodPost, "/clusters") > 0 {
				f.readbacks.Add(1)
			}
		case !strings.HasSuffix(r.URL.Path, "/auth/token"):
			f.writes.Add(1)
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clusters") {
				checkPinnedClusterRequest(t, r)
			}
		}
		next.ServeHTTP(w, r)
	})
	return claimAccessCase{}.server(t, mux).URL
}

func (f *pinnedPoolFixture) servePin(w http.ResponseWriter, r *http.Request) {
	if !f.applying.Load() {
		reads := f.pinReads.Add(1)
		if reads == 1 && f.failFirstPin {
			// This delay exceeds the transport's retry budget. The next
			// plan, rather than a transport retry, gets the success.
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if f.unavailable {
			http.NotFound(w, r)
			return
		}
	}
	writePinnedPoolVersion(w, 1)
}

func (f *pinnedPoolFixture) serveHead(w http.ResponseWriter, _ *http.Request) {
	f.headReads.Add(1)
	version := 1
	if f.applying.Load() {
		version = f.head
	}
	writePinnedPoolVersion(w, version)
}

func writePinnedPoolVersion(w http.ResponseWriter, version int) {
	workload := "training"
	if version == 2 {
		workload = "inference"
	}
	writeJSON(w, map[string]any{
		"id": "gpu", "status": "available", "version": version, "versionId": ver(version),
		"nodePools": []any{map[string]any{
			"id": "workers", "labels": map[string]string{"workload": workload},
			"taints": []map[string]string{{"key": "dedicated", "value": workload, "effect": "NoSchedule"}},
		}},
	})
}

func checkPinnedClusterRequest(t *testing.T, r *http.Request) {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("reading cluster create: %v", err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var sent struct {
		ClusterType string `json:"clusterType"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Errorf("decoding cluster create: %v", err)
	} else if sent.ClusterType != verRef(1) {
		t.Errorf("create requested %q, want %q", sent.ClusterType, verRef(1))
	}
}
