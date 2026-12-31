package acceptance

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2/hclwrite"
)

const (
	keepFailed   = "  on_failed = \"keep\"\n"
	stillFailed  = "The cluster is still failed"
	foundFailed  = "The cluster this apply found has failed"
	createFailed = "The cluster's create failed"
)

// builtCluster is a cluster that the fake built, beside a network that every
// step leaves alone. The platform's answers report it `failed` once fail runs.
type builtCluster struct {
	*cliRun
	id, path, uid string
	// display is the name used in the configuration when a step supplies none.
	// An empty name reads back as null, which import would save in state.
	display string
	// activeReads is how many more reads answer `active` before the failure.
	activeReads atomic.Int64
	// deletes counts the cluster deletes that this CLI run sent.
	deletes atomic.Int64
	// running makes the create's operation read `running` while the cluster is
	// `active`, as when it hasn't recorded its end yet.
	running bool
	// unreadable makes the reads after activeReads end in a server error.
	unreadable bool
	stage      string
	edit       func(row, operation map[string]any)
}

const neverFails = 1 << 40

func newBuiltCluster(t *testing.T, id string) *builtCluster {
	b := &builtCluster{cliRun: newCLIRun(t), id: id, path: clusterAPIPath(id), stage: "failed"}
	b.activeReads.Store(neverFails)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	proxyClusterRequests(t, b.cliRun, func(resp *http.Response) error { return editClusterRead(resp, b.path, b.read) },
		func(_ http.ResponseWriter, req *http.Request) bool {
			if req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, clusterAPIPath("")) {
				b.deletes.Add(1)
			}
			return false
		})
	return b
}

func (b *builtCluster) read(row map[string]any) int {
	operation, ok := row["operation"].(map[string]any)
	if !ok || row["state"] != "active" {
		return http.StatusOK
	}
	if b.activeReads.Add(-1) >= 0 {
		if b.running {
			operation["status"] = "running"
			delete(operation, "completedAt")
		}
		return http.StatusOK
	}
	if b.unreadable {
		clear(row)
		row["error"] = map[string]any{"code": http.StatusInternalServerError, "message": "fixture: internal error"}
		return http.StatusInternalServerError
	}
	row["state"], row["stateReason"], row["stateMessage"] = "failed", "INTERNAL", "lost"
	operation["status"], operation["reason"] = "failed", "INTERNAL"
	operation["completedAt"] = "2026-01-02T00:00:00Z" // The recovery window is over.
	operation["stages"] = []any{
		map[string]any{"key": "deploying-cluster", "status": "done"},
		map[string]any{"key": "bootstrapping-cluster", "status": b.stage},
		map[string]any{"key": "joining-workers", "status": "skipped"},
	}
	if b.edit != nil {
		b.edit(row, operation)
	}
	return http.StatusOK
}

// failAfter makes the cluster read `failed` after that many `active` reads.
func (b *builtCluster) failAfter(reads int64) { b.activeReads.Store(reads) }

func (b *builtCluster) configure(display, extras string) {
	b.t.Helper()
	b.write(createOutcomeConfig(b.id, cmp.Or(display, b.display), extras) + string(hclwrite.Format([]byte(fmt.Sprintf(`
resource "k0rdent_network" "beside" {
  id   = %q
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
`, b.id+"-net")))))
}

func (b *builtCluster) create(extras string) {
	b.t.Helper()
	b.configure("", extras)
	b.must("apply", "-auto-approve")
	b.uid = fakeUID(b.t, b.path)
}

// refuses checks that the apply fails, prints the expected diagnostic, and keeps the cluster.
func (b *builtCluster) refuses(says []string, args ...string) {
	b.t.Helper()
	out, code := b.runCode(append([]string{"apply"}, args...)...)
	if code != 1 {
		b.t.Fatalf("the apply on a failed cluster exited %d, want 1:\n%s", code, out)
	}
	mustSay(b.t, "the apply", out, says...)
	b.requireKept(out)
}

func (b *builtCluster) requireKept(out string) {
	b.t.Helper()
	if got := fakeUID(b.t, b.path); got != b.uid {
		b.t.Fatalf("the cluster is %q, want %q:\n%s", got, b.uid, out)
	}
}

// keptThenDestroyed follows the errors' advice for keeping the cluster, then
// destroys it with the configuration that has no `on_failed`.
func (b *builtCluster) keptThenDestroyed(extras string) {
	b.t.Helper()
	b.configure("", extras+keepFailed)
	b.requireKept(b.must("apply", "-auto-approve"))
	assertClusterInstance(b.t, b.cliRun, b.uid, "failed", false)
	b.configure("", extras)
	mustSay(b.t, "the destroy", b.must("destroy", "-auto-approve"), "2 destroyed")
}

// staysThroughApplies applies more than once, because the first apply saves
// `failed` over the `active` that state held.
func (b *builtCluster) staysThroughApplies(says string) {
	b.t.Helper()
	for range 3 {
		b.refuses([]string{says, "0 to destroy", "`on_failed = \"keep\"`"}, "-auto-approve")
	}
}

// A cluster that was built stays when the platform reports a failure that looks
// like its create's. Each case follows the error's advice for keeping it, then
// the destroy still removes it.
func TestAccCluster_ABuiltClusterIsNoFailedCreate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		id, extras string
		run        func(b *builtCluster)
	}{
		"its finished create reads failed": {id: "acc-built-kept", run: func(b *builtCluster) {
			b.create("")
			b.failAfter(0)
			b.staysThroughApplies(stillFailed)
		}},
		"an upgrade fails with a create's stages after state is lost": {id: "acc-built-lost", run: func(b *builtCluster) {
			b.edit = func(_, operation map[string]any) {
				operation["executionId"] = "of-the-upgrade"
				operation["startedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
			}
			b.create("")
			b.must("state", "rm", clusterType+".test")
			b.failAfter(0)
			b.staysThroughApplies(foundFailed)
		}},
		"it fails between a saved plan and its apply": {id: "acc-built-saved", run: func(b *builtCluster) {
			b.create("")
			b.configure("renamed", "")
			b.must("plan", "-out=saved.tfplan")
			b.failAfter(0)
			b.refuses(nil, "saved.tfplan")
			assertClusterInstance(b.t, b.cliRun, b.uid, "failed", false)
			b.configure("", "")
			b.staysThroughApplies(stillFailed)
		}},
		"it fails before its create's end is recorded": {id: "acc-built-running", extras: keepCreate, run: func(b *builtCluster) {
			b.running = true
			b.create(keepCreate)
			b.failAfter(0)
			b.staysThroughApplies(stillFailed)
		}},
		"it fails between a saved plan and its apply before its create's end is recorded": {id: "acc-built-saved-running", extras: keepCreate, run: func(b *builtCluster) {
			b.running = true
			b.create(keepCreate)
			b.configure("renamed", keepCreate)
			b.must("plan", "-out=saved.tfplan")
			b.failAfter(0)
			b.refuses(nil, "saved.tfplan")
			b.configure("", keepCreate)
			b.staysThroughApplies(stillFailed)
		}},
		"it fails in the apply that saw it active": {id: "acc-built-same", extras: keepCreate, run: func(b *builtCluster) {
			b.failAfter(1)
			b.create(keepCreate)
			assertClusterInstance(b.t, b.cliRun, b.uid, "failed", false)
			b.staysThroughApplies(stillFailed)
		}},
		"it fails in the takeover that saw it active": {id: "acc-built-takeover", run: func(b *builtCluster) {
			b.create("")
			b.must("state", "rm", clusterType+".test")
			// Two reads belong to planning. The third is the create's lookup.
			b.failAfter(3)
			b.refuses([]string{foundFailed, "0 to destroy", "`on_failed = \"keep\"`"}, "-auto-approve")
			if rows := b.must("state", "list"); strings.Contains(rows, clusterType) {
				b.t.Fatalf("the takeover saved a row that Terraform replaces:\n%s", rows)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBuiltCluster(t, tc.id)
			tc.run(b)
			b.keptThenDestroyed(tc.extras)
		})
	}
}

// A cluster whose create finished isn't replaced when it comes into state while
// it reads `failed`. Where the platform's answer is the one that a failed
// create leaves, the provider replaces the cluster, and what it says about
// keeping the cluster has to work.
func TestAccCluster_AFailedClusterComingIntoState(t *testing.T) {
	t.Parallel()
	lost := func(b *builtCluster) {
		b.create("")
		b.must("state", "rm", clusterAddr)
		b.failAfter(0)
	}
	imported := func(b *builtCluster) {
		lost(b)
		b.must("import", clusterAddr, b.id)
	}
	// Taking `on_failed = "keep"` out again doesn't replace a built cluster.
	staysWithoutKeep := func(b *builtCluster) {
		b.configure("", keepFailed)
		b.must("apply", "-auto-approve")
		b.configure("", "")
		b.staysThroughApplies(stillFailed)
	}
	for name, tc := range map[string]struct {
		id, stage string
		run       func(b *builtCluster)
	}{
		"taken over after every stage finished": {id: "acc-came-over", stage: "done", run: func(b *builtCluster) {
			lost(b)
			b.staysThroughApplies(foundFailed)
			staysWithoutKeep(b)
		}},
		"imported after every stage finished": {id: "acc-came-import", stage: "done", run: func(b *builtCluster) {
			imported(b)
			b.staysThroughApplies(stillFailed)
			staysWithoutKeep(b)
		}},
		"taken over with a failed stage": {id: "acc-came-over-stage", stage: "failed", run: func(b *builtCluster) {
			lost(b)
			b.refuses([]string{createFailed, "the next plan replaces it", "set `on_failed = \"keep\"`", "terraform untaint '<address>'"}, "-auto-approve")
			assertClusterInstance(b.t, b.cliRun, b.uid, "failed", true)
			b.configure("", keepFailed)
			b.must("untaint", clusterAddr)
		}},
		"imported with a failed stage": {id: "acc-came-import-stage", stage: "failed", run: func(b *builtCluster) {
			imported(b)
			mustSay(b.t, "the plan", b.must("plan"), "after its create failed", "1 to destroy", "set `on_failed = \"keep\"`")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBuiltCluster(t, tc.id)
			b.stage, b.display = tc.stage, "built"
			tc.run(b)
			b.keptThenDestroyed("")
		})
	}
}
