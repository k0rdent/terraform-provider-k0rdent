package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// requireNoToken checks that the cluster has no receipt and doesn't yet carry
// the walkthrough's configured token. Omitting create_token can still leave a
// random platform tag.
func (w walkthroughDir) requireNoToken(path string) {
	w.t.Helper()
	var cluster struct {
		Tags map[string]string
	}
	if err := json.Unmarshal(landscapeRead(w.t, path, http.StatusOK), &cluster); err != nil {
		w.t.Fatal(err)
	}
	if cluster.Tags[createTokenKey] == upgradeCreateToken || cluster.Tags[receiptTag] != "" {
		w.t.Fatal("the walkthrough needs a cluster without a configured create token or receipt")
	}
}

// The kind walkthrough has no reservations for a shrink. On hardware, give
// back the growth node before setting the token on the same cluster.
func (w walkthroughDir) resizeWithoutToken(c madeByPrevious, reservations bool) {
	w.t.Helper()
	if c.clusterType == "" || strings.Contains(c.clusterType, "/versions/") {
		w.t.Fatalf("expected an unversioned cluster type, got %q", c.clusterType)
	}
	w.requireNoToken(c.path)
	initial := c.sizes[c.pool]
	c.sizes[c.pool] = w.scaleAfterUpgrade(c.addr, c.path, c.pool, c.madeUID, initial)
	if !reservations || c.sizes[c.pool] == initial {
		return // no hosts, or the API required refusal of growth from zero
	}
	w.requireNoToken(c.path)
	w.edit("main.tf", replaceOnce(walkthroughPoolCount+" + 1", walkthroughPoolCount))
	w.appliesSaved("shrink", c.addr, "update")
	counts, err := poolCounts(landscapeRead(w.t, c.path, http.StatusOK))
	if got, ok := counts[c.pool]; err != nil || !ok || got != initial {
		w.t.Fatalf("after shrinking %s to %d got %v: %v", c.pool, initial, counts, err)
	}
	w.sameUID(c.addr, c.madeUID)
	c.sizes[c.pool] = initial
	w.t.Logf("returned %s to %d before setting a token", c.pool, initial)
}

// Run the usual cleanup as a required check. Keep the fallback cleanup until
// the destroy command itself starts.
func (w walkthroughDir) destroyWithoutToken(leftover *bool) ([]byte, error) {
	w.t.Helper()
	c := upgradedCluster(w.t, w, w.fullClusterAddress())
	path := c.path()
	w.requireNoToken(path)
	*leftover = false
	destroy := func() ([]byte, error) { return w.try("destroy", "-auto-approve", "-input=false") }
	if w.destroyReceipts != nil {
		destroy = func() ([]byte, error) { return w.tryCleanupDestroy(landscapeHardware) }
	}
	output, err := destroy()
	if err == nil {
		landscapeRead(w.t, path, http.StatusNotFound)
	}
	return output, err
}

// fullClusterAddress identifies the cluster in full/. Unlike v0.1.0, this
// version uses count because build.cluster can disable the cluster.
func (w walkthroughDir) fullClusterAddress() string {
	w.t.Helper()
	single := clusterType + ".this"
	if slices.Contains(strings.Fields(w.run("state", "list")), single) {
		return single
	}
	return single + "[0]"
}

// Exercise the hardware checks without downloading a previous release.
func TestUpgradeTokenlessWalkthroughs(t *testing.T) {
	fakeOnly(t, "the fixture supplies a local walkthrough")
	t.Parallel()
	for _, check := range []string{testmatrix.UpgradeResize, testmatrix.UpgradeDestroy} {
		t.Run(check, func(t *testing.T) {
			t.Parallel()
			cli := newCLIRun(t)
			id := "acc-" + check
			t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
			cli.write(fmt.Sprintf(`
locals {
  workers = { node_count_min = 0 }
}

resource %q "this" {
  count        = 1
  id           = %q
  cluster_type = %q
  node_pool    = { %q = { %s } }
}
`, clusterType, id, clusterTypeRef, accWorkerPool, walkthroughPoolCount))
			cli.must("apply", "-auto-approve")
			recorder := newPipelineRecorder(t, endpoint)
			w := walkthroughDir{t: t, dir: cli.dir, env: append(append(quietEnviron(), matrixTestEnv(t)...), "TF_CLI_CONFIG_FILE="+cli.rc,
				"K0RDENT_ENDPOINT="+recorder.endpoint)}
			if check == testmatrix.UpgradeDestroy {
				leftover := true
				if _, err := w.destroyWithoutToken(&leftover); err != nil {
					t.Fatal(err)
				}
				if leftover || len(recorder.writesSince(0)) != 1 {
					t.Fatal("expected the walkthrough to destroy its cluster")
				}
				return
			}
			addr := clusterType + ".this[0]"
			row := upgradedCluster(t, w, addr)
			w.resizeWithoutToken(madeByPrevious{upgradedClusterRow: row, addr: addr, path: clusterAPIPath(id),
				madeUID: row.uid, pool: accWorkerPool, sizes: map[string]int{accWorkerPool: 0}}, true)
			scale := pipelineRequest{method: http.MethodPost, path: clusterAPIPath(id) + "/scale", status: http.StatusOK}
			if got := recorder.writesSince(0); !slices.Equal(got, []pipelineRequest{scale, scale}) {
				t.Fatalf("expected a grow and shrink, got %v", got)
			}
		})
	}
}
