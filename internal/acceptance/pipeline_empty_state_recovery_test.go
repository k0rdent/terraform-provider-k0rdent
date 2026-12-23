package acceptance

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

const receiptTag = "terraform-provider-k0rdent/create-receipt"

func TestAccPipeline_RecoverFailedClusterFromEmptyState(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the fixture seeds a failed or still-creating cluster on demand")
	t.Run("destructive-plans", testDestructiveAdoptionPlans)
	t.Run("tainted", func(t *testing.T) {
		p := preparePipelineRun(t, "tainted", &pipelineFastMirror)
		defer p.verifyBackend()
		p.initGuideModule()
		uid := p.create(true)
		p.expect(0, "taint", p.keyedAddress())
		start := p.recorder.mark()
		p.addEnv("TF_VAR_adopt_only", "true")
		out, _ := p.plan("adopt", 1)
		mustSay(t, "tainted adoption", out, "Adopt-only cannot create or replace a cluster")
		p.requireNoWrites(start, "tainted adoption")
		if rows := p.state(); len(rows) != 1 || rows[0].status != "tainted" || rows[0].attributes.UID != uid {
			t.Fatal("the refusal did not preserve the tainted state row")
		}
	})
	t.Run("changed-receipt", func(t *testing.T) {
		t.Parallel()
		p := preparePipelineRun(t, "receipt", &pipelineFastMirror)
		defer p.verifyBackend()
		uid := p.seedInState(p.token, neverSettles, "creating")
		p.planRecoveryDestroy(uid, "creating")

		// A different owner takes over the same UID between plan and apply.
		changed := pipelineRandomHex(t, 16)
		tags := p.observe().Tags
		tags[receiptTag] = changed
		if err := patchFake(p.path, string(mustJSON(t, map[string]any{"tags": tags}))); err != nil {
			t.Fatal(err)
		}
		start := p.recorder.mark()
		out := p.apply("destroy")
		mustSay(t, "stale destroy", out, "different create receipt", "sent no delete")
		p.requireNoManagedState()
		if row := p.observe(); row.UID != uid || row.Tags[receiptTag] != changed || row.Tags[createTokenKey] != p.token {
			t.Fatal("saved destroy did not preserve the cluster with the changed receipt")
		}
		p.requireNoWrites(start, "saved destroy with a changed receipt")
	})
	t.Run("unnamed", func(t *testing.T) {
		t.Parallel()
		p := preparePipelineRun(t, "unnamed", &pipelineFastMirror)
		defer p.verifyBackend()
		uid := p.seedInState(p.token, "", "active")
		p.planRecoveryDestroy(uid, "active")
		p.checkDisplay(uid, "")
		p.applyRecoveryDestroy("active")
	})
	for _, tc := range []struct{ state, display string }{
		{"failed", createFails},
		{"creating", neverSettles},
	} {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			p := preparePipelineRun(t, "empty-state", &pipelineFastMirror)
			defer p.verifyBackend()
			uid := p.seedInState(p.token, tc.display, tc.state)
			p.planRecoveryDestroy(uid, tc.state)
			p.applyRecoveryDestroy(tc.state)
		})
	}
}

func testDestructiveAdoptionPlans(t *testing.T) {
	p := newGuidePipeline(t, "protected")
	defer p.verifyBackend()
	uid := p.create(true)
	p.addEnv("TF_VAR_adopt_only", "true")
	refuse := func(label, summary string, args ...string) {
		t.Helper()
		start := p.recorder.mark()
		out := p.expect(1, args...)
		mustSay(t, label, out, summary)
		p.requireNoManualRecovery(label, out)
		p.checkState(uid, "active", true)
		p.requireNoWrites(start, label)
	}

	const deletion = "Adopt-only cannot delete a resource"
	// The original row has adopt_only=false. A lookup miss removes its
	// key without leaving a configured instance to inspect.
	p.addEnv("TF_VAR_cluster_id", "absent-"+pipelineRandomHex(t, 6))
	refuse("missing key", deletion, "plan")
	p.addEnv("TF_VAR_cluster_id", p.name)

	module := testutil.AdoptOnlyModule()
	write := func(config string) { writeFile(t, filepath.Join(p.dir, "main.tf"), config) }
	providerOnly, _, found := strings.Cut(module, `data "k0rdent_kubernetes_clusters"`)
	if !found {
		t.Fatal("missing recovery lookup")
	}
	write(providerOnly)
	refuse("removed resource", deletion, "plan")

	// Without a moved block the new address imports the same UID while
	// Core plans a standalone delete for the old address.
	write(strings.NewReplacer(`"test" {`, `"renamed" {`, ".test[", ".renamed[").Replace(module))
	refuse("import and delete", deletion, "plan")
	refuse("implicit apply plan", deletion, "apply", "-auto-approve")

	const replacement = "Adopt-only cannot create or replace a cluster"
	write(module)
	refuse("delete first", replacement, "plan", "-replace="+p.keyedAddress())
	write(strings.Replace(module, "  lifecycle {", "  lifecycle {\n    create_before_destroy = true", 1))
	refuse("create first", replacement, "plan", "-replace="+p.keyedAddress())

	write(module)
	p.adopt()
	refuse("destroy during adoption", deletion, "plan", "-destroy")
	p.destroy(1, uid)
	p.requireCreates(1)
}

func (p *pipelineRun) planRecoveryDestroy(uid, state string) {
	p.t.Helper()
	receipt := p.observe().Tags[receiptTag]
	if receipt == "" {
		p.t.Fatal("the seeded cluster has no create receipt")
	}
	start := p.recorder.mark()
	p.initGuideModule()
	p.addEnv("TF_VAR_adopt_only", "true")
	p.requireNoManagedState()

	_, plan := p.plan("adopt", 0)
	changes := pipelineManagedChanges(plan)
	if len(changes) != 1 || changes[0].Address != p.keyedAddress() || changes[0].Change.Importing == nil {
		p.t.Fatalf("empty state did not plan an import of %s", p.keyedAddress())
	}
	p.requireActions("adopt", plan, "update")
	p.apply("adopt")
	held := p.checkState(uid, state, true)
	if got, want := held.attributes.ReceiptDigest, fmt.Sprintf("%x", sha256.Sum256([]byte(receipt))); got != want {
		p.t.Fatalf("adopted create_receipt_digest = %q, want %q", got, want)
	}
	if row := p.observe(); row.UID != uid || row.State != state || row.Tags[createTokenKey] != p.token || row.Tags[receiptTag] != receipt {
		p.t.Fatalf("adoption changed the fixture's identity, lifecycle state or ownership (UID %s, state %s)", row.UID, row.State)
	}
	p.planDestroy("destroy", uid)
	p.requireNoWrites(start, "init, adoption and destroy planning")
}

func (p *pipelineRun) applyRecoveryDestroy(state string) {
	p.t.Helper()
	start := p.recorder.mark()
	p.apply("destroy")
	p.requireNoManagedState()
	p.requireGone()
	var writes []pipelineRequest
	if state == "creating" {
		writes = append(writes,
			pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusConflict},
			pipelineRequest{method: http.MethodPost, path: p.path + "/cancel", status: http.StatusAccepted})
	}
	writes = append(writes, pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusNoContent})
	p.requireWrites(start, "saved destroy", writes...)
	p.requireCreates(1) // The fixture seed is the only create request.
}

func (p *pipelineRun) initGuideModule() {
	p.t.Helper()
	writeFile(p.t, filepath.Join(p.dir, "main.tf"), testutil.AdoptOnlyModule())
	writeFile(p.t, filepath.Join(p.dir, "backend.tf"), "terraform {\n  backend \"http\" {}\n}\n")
	p.init()
}

// Exercise the seed request without starting the CLI or a loopback server.
func TestPipelineRecoverySeed(t *testing.T) {
	t.Parallel()
	const token = "original-token"
	var tags map[string]string
	api := stubClusterSeedAPI(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			var body pipelineCluster
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			tags = body.Tags
		}
		if err := json.NewEncoder(w).Encode(pipelineCluster{UID: "one", State: "failed", Tags: tags}); err != nil {
			t.Fatal(err)
		}
	})
	p := &pipelineRun{client: api.client, cliRun: &cliRun{t: t}, name: "one", path: clusterCollection + "/one", token: token,
		mintToken: api.token, recorder: &pipelineRecorder{endpoint: api.endpoint}, owned: map[string]bool{}}
	p.seedInState(token, createFails, "failed")
	if tags[createTokenKey] != token || tags[receiptTag] == "" || tags[receiptTag] == token {
		t.Fatal("the fixture must send both the create token and a separate receipt")
	}
}
