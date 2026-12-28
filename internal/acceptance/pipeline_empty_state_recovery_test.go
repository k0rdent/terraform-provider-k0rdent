package acceptance

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

const receiptTag = "terraform-provider-k0rdent/create-receipt"

func TestAccPipeline_RecoverFailedClusterFromEmptyState(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the fixture seeds a failed or still-creating cluster on demand")
	t.Run("destructive-plans", testDestructiveAdoptionPlans)
	t.Run("kept-cluster", testAdoptionKeepsTheCluster)
	t.Run("tainted", func(t *testing.T) {
		p := preparePipelineRun(t, "tainted", &pipelineFastMirror)
		defer p.verifyBackend()
		p.initGuideModule()
		uid := p.create()
		p.expect(0, "taint", p.address())
		start := p.recorder.mark()
		p.addEnv("TF_VAR_adopt_only", "true")
		_, plan := p.plan("adopt", 0)
		p.requireActions("tainted adoption", plan, "delete+create")
		p.apply("adopt")
		p.requireNoWrites(start, "tainted adoption")
		p.checkState(uid, "active")
		p.destroy(uid)
		p.requireCreates(1)
	})
	t.Run("changed-token", func(t *testing.T) {
		t.Parallel()
		p := preparePipelineRun(t, "changed-token", &pipelineFastMirror)
		defer p.verifyBackend()
		uid := p.seedInState(p.token, neverSettles, "creating")
		p.planRecoveryDestroy(uid, "creating")

		// The row belongs to a UID. Tags that change between plan and apply
		// don't make it another cluster.
		tags := p.observe().Tags
		tags[receiptTag], tags[createTokenKey] = pipelineRandomHex(t, 16), pipelineRandomHex(t, 16)
		if err := patchFake(p.path, string(mustJSON(t, map[string]any{"tags": tags}))); err != nil {
			t.Fatal(err)
		}
		p.applyRecoveryDestroy(uid, "creating")
	})
	t.Run("another-uid", func(t *testing.T) {
		t.Parallel()
		p := preparePipelineRun(t, "remade", &pipelineFastMirror)
		defer p.verifyBackend()
		uid := p.seedInState(p.token, neverSettles, "creating")
		p.planRecoveryDestroy(uid, "creating")

		// Another cluster has the name between plan and apply, with every tag
		// of the first one.
		tags := p.observe().Tags
		p.cleanup() // It goes through the recorder, so the next create can wait for the quota.
		other := p.seedInState(p.token, neverSettles, "creating")
		if err := patchFake(p.path, string(mustJSON(t, map[string]any{"tags": tags}))); err != nil {
			t.Fatal(err)
		}
		before := p.observe()
		start := p.recorder.mark()
		mustSay(t, "stale destroy", p.apply("destroy"), "is another cluster now", other, "The destroy sent nothing to it")
		p.requireNoManagedState()
		if after := p.observe(); other == uid || !reflect.DeepEqual(after, before) {
			t.Fatalf("saved destroy changed another cluster from %+v to %+v", before, after)
		}
		p.requireNoWrites(start, "saved destroy over another cluster")
	})
	t.Run("unnamed", func(t *testing.T) {
		t.Parallel()
		p := preparePipelineRun(t, "unnamed", &pipelineFastMirror)
		defer p.verifyBackend()
		uid := p.seedInState(p.token, "", "active")
		p.planRecoveryDestroy(uid, "active")
		if got := p.observe().DisplayName; got != "" {
			t.Fatalf("the adoption named the cluster %q", got)
		}
		p.applyRecoveryDestroy(uid, "active")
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
			p.applyRecoveryDestroy(uid, tc.state)
		})
	}
}

// testDestructiveAdoptionPlans checks that the provider's `adopt_only` setting
// blocks plans that would create, replace, or delete a cluster outside the
// permitted adoption flow.
func testDestructiveAdoptionPlans(t *testing.T) {
	p := newGuidePipeline(t, "protected")
	defer p.verifyBackend()
	write := func(config string) { writeFile(t, filepath.Join(p.dir, "main.tf"), config) }
	guarded := testutil.AdoptOnlyModule() + "\nprovider \"k0rdent\" {\n  adopt_only = var.adopt_only\n}\n"
	module := keyedModule(guarded)
	p.keyed = true
	write(module)
	uid := p.create()
	p.addEnv("TF_VAR_adopt_only", "true")
	refuse := func(label, summary string, args ...string) {
		t.Helper()
		start := p.recorder.mark()
		out := p.expect(1, args...)
		mustSay(t, label, out, summary)
		p.requireNoManualRecovery(label, out)
		p.checkState(uid, "active")
		p.requireNoWrites(start, label)
	}

	const deletion = "Adopt-only cannot delete a resource"
	// Removing the original key from `for_each` leaves no configuration for that
	// row.
	p.addEnv("TF_VAR_cluster_id", "absent-"+pipelineRandomHex(t, 6))
	refuse("missing key", deletion, "plan")
	p.addEnv("TF_VAR_cluster_id", p.name)

	noCluster, _, found := strings.Cut(guarded, "resource "+strconv.Quote(clusterType))
	if !found {
		t.Fatal("the module has no cluster")
	}
	write(noCluster + "provider \"k0rdent\" {\n  adopt_only = var.adopt_only\n}\n")
	refuse("removed resource", deletion, "plan")
	refuse("implicit apply plan", deletion, "apply", "-auto-approve")
	// Without a moved block, the old address is a delete of its own.
	write(strings.Replace(module, `"test" {`, `"renamed" {`, 1))
	refuse("new address", deletion, "plan")

	const replacement = "Adopt-only cannot create or replace a resource"
	providersOnly := strings.Replace(module, "  adopt_only        = var.adopt_only\n", "", 1)
	write(providersOnly)
	refuse("delete first", replacement, "plan", "-replace="+p.address())
	write(strings.Replace(providersOnly, "  lifecycle {", "  lifecycle {\n    create_before_destroy = true", 1))
	refuse("create first", replacement, "plan", "-replace="+p.address())

	write(module)
	p.adopt()
	refuse("destroy during adoption", deletion, "plan", "-destroy")
	// This module passes the variable to the provider too.
	p.addEnv("TF_VAR_adopt_only", "false")
	p.destroy(uid)
	p.requireCreates(1)
}

// testAdoptionKeepsTheCluster checks that both forced replacement orders and a
// move with `adopt_only` preserve the cluster without writes. Without a `moved`
// block, Terraform plans an ordinary delete at the old address. The plan must
// describe its effect.
func testAdoptionKeepsTheCluster(t *testing.T) {
	p := newGuidePipeline(t, "kept")
	defer p.verifyBackend()
	write := func(config string) { writeFile(t, filepath.Join(p.dir, "main.tf"), config) }
	uid := p.create()
	p.addEnv("TF_VAR_adopt_only", "true")
	module := testutil.AdoptOnlyModule()
	start := p.recorder.mark()
	for label, order := range map[string]struct{ config, actions string }{
		"delete-first": {module, "delete+create"},
		"create-first": {strings.Replace(module, "  lifecycle {", "  lifecycle {\n    create_before_destroy = true", 1), "create+delete"},
	} {
		write(order.config)
		_, plan := p.plan(label, 0, "-replace="+p.address())
		p.requireActions(label, plan, order.actions)
		p.apply(label)
		p.requireNoWrites(start, label)
		p.checkState(uid, "active")
	}
	renamed := strings.Replace(module, `"test" {`, `"renamed" {`, 1)
	write(renamed)
	out, plan := p.plan("not-moved", 0)
	p.requireActions("a new address without a moved block", plan, "create", "delete")
	mustSay(t, "a new address without a moved block", out, "add a `moved` block first")
	write(renamed + fmt.Sprintf("\nmoved {\n  from = %[1]s.test\n  to   = %[1]s.renamed\n}\n", clusterType))
	p.plan("renamed", 0)
	p.apply("renamed")
	p.requireNoWrites(start, "a new address")
	if rows := p.state(); len(rows) != 1 || rows[0].name != "renamed" || rows[0].status == "tainted" || rows[0].attributes.UID != uid {
		t.Fatalf("state = %+v, want one row at the new address for UID %s", rows, uid)
	}
	p.expect(0, "destroy", "-auto-approve")
	p.requireNoManagedState()
	p.requireGone()
	p.requireCreates(1)
}

func (p *pipelineRun) planRecoveryDestroy(uid, state string) {
	p.t.Helper()
	tags := p.observe().Tags
	start := p.recorder.mark()
	p.initGuideModule()
	p.requireNoManagedState()
	p.planAdoption("adopt", uid)
	p.apply("adopt")
	held := p.checkState(uid, state)
	if got, want := held.attributes.TokenDigest, fmt.Sprintf("%x", sha256.Sum256([]byte(p.token))); got != want {
		p.t.Fatalf("adopted create_token_digest = %q, want %q", got, want)
	}
	if row := p.observe(); row.UID != uid || row.State != state || !maps.Equal(row.Tags, tags) {
		p.t.Fatalf("adoption changed the cluster's identity, lifecycle state or tags (UID %s, state %s)", row.UID, row.State)
	}
	p.planDestroy("destroy", uid)
	p.requireNoWrites(start, "init, adoption and destroy planning")
}

func (p *pipelineRun) applyRecoveryDestroy(uid, state string) {
	p.t.Helper()
	start := p.recorder.mark()
	p.apply("destroy")
	p.confirmDestroyed(uid, start)
	p.requireNoManagedState()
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
