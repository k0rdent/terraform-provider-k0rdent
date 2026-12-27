package provider

import (
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type clusterIntentRun struct {
	p        *slowPlatform
	r        *protocolRun
	endpoint string
	prior    tftypes.Value
	proof    []byte
}

func (w *clusterIntentRun) defaults(t *testing.T, tags tftypes.Value) {
	t.Helper()
	_, obj := providerSchema(t)
	cfg := configWith(t, obj, map[string]tftypes.Value{
		"endpoint": str(w.endpoint), "region": str("test"), "project": str("test"),
		"poll_interval": str("5ms"), defaultTagsAttribute: tags,
	})
	dv, err := tfprotov6.NewDynamicValue(obj, cfg.Raw)
	if err != nil {
		t.Fatal(err)
	}
	w.r.configureWith(func() {
		t.Helper()
		resp, err := w.r.ps.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: &dv})
		if err != nil {
			t.Fatal(err)
		}
		if errs := diagnosticErrors(resp.Diagnostics); len(errs) != 0 {
			t.Fatal(errs)
		}
	})
}

func intentTags(owner string) tftypes.Value {
	return tfTags(map[string]string{"team": "ml", "owner": owner})
}

func checkIntentTags(t *testing.T, state, want tftypes.Value) {
	t.Helper()
	if got := recoveryValue(t, state, tagsAllAttribute); !got.Equal(want) {
		t.Errorf("tags_all = %s, want %s", got, want)
	}
}

func startClusterIntent(t *testing.T) *clusterIntentRun {
	t.Helper()
	p, r := resumableRunWithTimeouts(t, "cluster", nil)
	w := &clusterIntentRun{p: p, r: r, endpoint: p.serve().URL}
	w.defaults(t, tfTags(map[string]string{"owner": "pipeline"}))
	r.config = withValues(t, r.config, map[string]tftypes.Value{
		"tags": tfTags(map[string]string{"team": "ml"}), onCreateTimeoutAttribute: str(createTimeoutKeeps),
	})
	first := interruptedCreate(r, p)
	if errs := diagnosticErrors(first.diags); len(errs) != 0 || first.state.IsNull() || !r3Marker(t, first.private) {
		t.Fatalf("expected a retained create after interruption, got %s", protoDiagText(first.diags))
	}
	w.prior, w.proof = r.read(first.state, first.private)
	if stateOf(t, w.prior) != "creating" || !r3Marker(t, w.proof) {
		t.Fatal("refresh lost the pending create")
	}
	checkIntentTags(t, w.prior, intentTags("pipeline"))
	return w
}

func (w *clusterIntentRun) plan(t *testing.T, want tftypes.Value) protoPlan {
	t.Helper()
	plan := w.r.plan(w.prior, w.proof)
	if len(plan.replace) != 0 || plan.state.Equal(w.prior) {
		t.Fatal("expected an in-place recovery")
	}
	checkIntentTags(t, plan.state, want)
	return plan
}

func clusterTagsWithOwner(t *testing.T, body map[string]any, owner string) map[string]any {
	t.Helper()
	original, ok := body["tags"].(map[string]any)
	if !ok || original == nil {
		t.Errorf("expected cluster tags, got %T", body["tags"])
		return nil
	}
	tags := maps.Clone(original)
	tags["owner"] = owner
	return tags
}

// The first recovery GET still reports creating. Only that response sees the
// temporary owner. Later reads see the stored tags until a PATCH changes them.
func (w *clusterIntentRun) firstRecoveryRead(t *testing.T, body map[string]any, temporaryOwner, terminal string) {
	t.Helper()
	if body["state"] != "creating" {
		t.Errorf("first read returned %v", body["state"])
	}
	if temporaryOwner != "" {
		body["tags"] = clusterTagsWithOwner(t, body, temporaryOwner)
	}
	if terminal == "failed" {
		w.p.setField("stateReason", "CANCELLED")
	}
	w.p.set(terminal)
}

func (w *clusterIntentRun) watchRecovery(t *testing.T, temporaryOwner, terminal string) *atomic.Bool {
	t.Helper()
	p := w.p
	var started, settled atomic.Bool
	p.setAnswer(func(req *http.Request, body map[string]any) {
		if !strings.HasSuffix(req.URL.Path, "/"+p.id) {
			return
		}
		if req.Method == http.MethodPatch {
			if !settled.Load() || body["state"] != "active" {
				t.Error("PATCH before confirmed settlement")
			}
			return
		}
		if req.Method != http.MethodGet {
			return
		}
		if !started.Swap(true) {
			w.firstRecoveryRead(t, body, temporaryOwner, terminal)
		} else if body["state"] == terminal {
			settled.Store(true)
		}
	})
	return &settled
}

func (w *clusterIntentRun) recover(t *testing.T, plan protoPlan, temporaryOwner, terminal string, patches int) applied {
	t.Helper()
	p := w.p
	settled := w.watchRecovery(t, temporaryOwner, terminal)
	got := w.r.apply(t.Context(), w.prior, plan)
	if !settled.Load() {
		t.Fatalf("no %s read during recovery: %s", terminal, protoDiagText(got.diags))
	}
	for method, want := range map[string]int{http.MethodPost: 1, http.MethodPatch: patches, http.MethodDelete: 0, http.MethodPut: 0} {
		if n := p.sent(method, ""); n != want {
			t.Errorf("%s count = %d, want %d", method, n, want)
		}
	}
	if got.state.IsNull() || stateOf(t, got.state) != terminal || r3Marker(t, got.private) {
		t.Fatalf("expected settled %s state, got %s with %s", terminal, got.state, protoDiagText(got.diags))
	}
	return got
}

func TestClusterRecoveryPureWaitReportsTagDrift(t *testing.T) {
	w := startClusterIntent(t)
	plan := w.plan(t, intentTags("pipeline"))
	w.p.mu.Lock()
	tags := clusterTagsWithOwner(t, w.p.body, "server")
	w.p.mu.Unlock()
	w.p.setField("tags", tags)
	got := w.recover(t, plan, "", "active", 0)
	containsAll(t, "tag drift", strings.Join(diagnosticErrors(got.diags), "\n"), tagsAllAttribute, "Plan again")
	checkIntentTags(t, got.state, intentTags("server"))
	fresh, proof := w.r.read(got.state, got.private)
	checkIntentTags(t, fresh, intentTags("server"))
	next := w.r.plan(fresh, proof)
	if len(next.replace) != 0 || next.state.Equal(fresh) {
		t.Fatal("expected a separate in-place tag correction")
	}
	checkIntentTags(t, next.state, intentTags("pipeline"))
}

func TestClusterRecoveryDefaultEditSurvivesMatchingPreflight(t *testing.T) {
	w := startClusterIntent(t)
	w.defaults(t, tfTags(map[string]string{"owner": "release"}))
	plan := w.plan(t, intentTags("release"))
	got := w.recover(t, plan, "release", "active", 1)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	checkIntentTags(t, got.state, intentTags("release"))
	fresh, proof := w.r.read(got.state, got.private)
	checkIntentTags(t, fresh, intentTags("release"))
	if next := w.r.plan(fresh, proof); len(next.replace) != 0 || !next.state.Equal(fresh) {
		t.Fatal("the default edit needs another apply")
	}
}

func TestClusterRecoveryCancellationKeepsOriginalIntent(t *testing.T) {
	for _, tc := range []struct{ name, owner string }{{"unchanged", ""}, {"temporary tag drift", "server"}} {
		t.Run(tc.name, func(t *testing.T) {
			w := startClusterIntent(t)
			w.r.config = withValues(t, w.r.config, map[string]tftypes.Value{onFailedAttribute: str(failedKept)})
			plan := w.plan(t, intentTags("pipeline"))
			got := w.recover(t, plan, tc.owner, "failed", 0)
			if errs := diagnosticErrors(got.diags); len(errs) != 0 {
				t.Fatal(errs)
			}
			containsAll(t, "retained cancellation", protoDiagText(got.diags), "cancelled", "CANCELLED")
			checkIntentTags(t, got.state, intentTags("pipeline"))
		})
	}
}

func TestClusterRecoveryDefersUnknownTags(t *testing.T) {
	unknown := tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, tftypes.UnknownValue)
	for _, input := range []string{"tags", defaultTagsAttribute} {
		t.Run(input, func(t *testing.T) {
			w := startClusterIntent(t)
			config := w.r.config
			if input == "tags" {
				w.r.config = withValues(t, config, map[string]tftypes.Value{"tags": unknown})
			} else {
				w.defaults(t, unknown)
			}
			w.plan(t, unknown)
			w.r.config = withValues(t, config, map[string]tftypes.Value{"tags": tfTags(map[string]string{"team": "ml"})})
			w.defaults(t, tfTags(map[string]string{"owner": "pipeline"}))
			plan := w.plan(t, intentTags("pipeline"))
			got := w.recover(t, plan, "", "active", 0)
			if errs := diagnosticErrors(got.diags); len(errs) != 0 {
				t.Fatal(errs)
			}
			checkIntentTags(t, got.state, intentTags("pipeline"))
		})
	}
}

func TestClusterRecoveryCancellationRejectsDefaultEdit(t *testing.T) {
	for _, tc := range []struct{ name, preflight string }{
		{"original tags", ""},
		{"preflight matches edit", "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCancelledClusterEdit(t, tc.preflight)
		})
	}
}

func checkCancelledClusterEdit(t *testing.T, preflight string) {
	t.Helper()
	w := startClusterIntent(t)
	uid := protocolPrivateUID(t, w.proof)
	w.defaults(t, tfTags(map[string]string{"owner": "release"}))
	plan := w.plan(t, intentTags("release"))
	if onlyResume(plan.state, w.prior) {
		t.Fatal("the plan lost the default tag edit")
	}
	// Even a matching preflight mustn't turn the edit into a warning-only wait.
	settled := w.watchRecovery(t, preflight, "failed")
	got := w.r.apply(t.Context(), w.prior, plan)
	checkStoppedCreateWrites(t, w.p)
	if !settled.Load() {
		t.Fatal("apply never observed the cancelled create")
	}
	containsAll(t, "cancelled edit", strings.Join(diagnosticErrors(got.diags), "\n"), "CANCELLED")
	if got.state.IsNull() || protocolPrivateUID(t, got.private) != uid || r3Marker(t, got.private) {
		t.Fatal("cancellation lost the cluster or left its create pending")
	}
	if preflight == "" {
		checkIntentTags(t, got.state, intentTags("pipeline"))
	}
	// The preflight value was temporary. Read the stored tags independently.
	fresh, proof := w.r.read(got.state, got.private)
	if stateOf(t, fresh) != failedState || protocolPrivateUID(t, proof) != uid {
		t.Fatal("refresh lost the original failed cluster")
	}
	checkIntentTags(t, fresh, intentTags("pipeline"))
	checkStoppedCreateWrites(t, w.p)
}

func TestClusterRecoveryUnknownTagsResolveToEdit(t *testing.T) {
	team := tfTags(map[string]string{"team": "ml"})
	inherited := tfTags(map[string]string{"owner": "pipeline"})
	for _, tc := range []struct {
		name, input            string
		tags, defaults, merged tftypes.Value
	}{
		{"change default", defaultTagsAttribute, team, tfTags(map[string]string{"owner": "release"}), intentTags("release")},
		{"add default", defaultTagsAttribute, team, tfTags(map[string]string{"owner": "pipeline", "stage": "test"}),
			tfTags(map[string]string{"team": "ml", "owner": "pipeline", "stage": "test"})},
		{"remove default", defaultTagsAttribute, team, tfTags(nil), team},
		{"add explicit tag", "tags", tfTags(map[string]string{"team": "ml", "stage": "test"}), inherited,
			tfTags(map[string]string{"team": "ml", "stage": "test", "owner": "pipeline"})},
		{"override default", "tags", intentTags("release"), inherited, intentTags("release")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startClusterIntent(t)
			unknown := tftypes.NewValue(team.Type(), tftypes.UnknownValue)
			if tc.input == defaultTagsAttribute {
				w.defaults(t, unknown)
			} else {
				w.r.config = withValues(t, w.r.config, map[string]tftypes.Value{"tags": unknown})
			}
			initial := w.plan(t, unknown)
			w.defaults(t, tc.defaults)
			w.r.config = withValues(t, w.r.config, map[string]tftypes.Value{"tags": tc.tags})
			final := w.plan(t, tc.merged)
			conforms(t, initial.state, final.state)
			w.checkResolvedTagEdit(t, final, tc.tags, tc.merged)
		})
	}
}

func (w *clusterIntentRun) checkResolvedTagEdit(t *testing.T, plan protoPlan, tags, merged tftypes.Value) {
	t.Helper()
	uid := protocolPrivateUID(t, w.proof)
	checkStoppedCreateWrites(t, w.p)
	got := w.recover(t, plan, "", "active", 1)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if w.p.sent(http.MethodPatch, "/"+w.p.id) != 1 {
		t.Error("expected one PATCH to the original cluster")
	}
	fresh, proof := w.r.read(got.state, got.private)
	if protocolPrivateUID(t, got.private) != uid || protocolPrivateUID(t, proof) != uid {
		t.Error("recovery changed the private UID")
	}
	for _, state := range []tftypes.Value{plan.state, got.state, fresh} {
		if explicit := recoveryValue(t, state, "tags"); !explicit.Equal(tags) {
			t.Errorf("explicit tags = %s, want %s", explicit, tags)
		}
		checkIntentTags(t, state, merged)
	}
	if next := w.r.plan(fresh, proof); len(next.replace) != 0 || !next.state.Equal(fresh) {
		t.Error("resolved tag edit needs another apply")
	}
}
