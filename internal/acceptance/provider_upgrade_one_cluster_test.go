package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// TestAccPipeline_PreviousReleaseCluster runs the upgrade test's cluster
// directory and ScaleAClusterFromThePreviousRelease on one cluster. It runs
// first on hardware. Other clusters wait for its first check to pass.
func TestAccPipeline_PreviousReleaseCluster(t *testing.T) { //nolint:paralleltest // it sets environment variables for the whole process
	runPreviousReleaseCluster(t, nil)
}

func runPreviousReleaseCluster(t *testing.T, broken map[string]func(*testing.T, *oldCluster)) {
	t.Helper()
	t.Setenv("DIRS", changedWalkthrough)
	t.Setenv("UPGRADE_EXCEPT", "")
	up, ok := setUpUpgrade(t)
	if !ok {
		return
	}
	up.change = upgradeChange{testmatrix.UpgradeOneClusterCase, func(t *testing.T, up upgradeRun, w walkthroughDir) {
		runOldCluster(t, up, w, broken)
	}}
	up.runWalkthroughs(t, func(*tfjson.State) {})
}

// oldCluster is the cluster created by the previous release. Keep its original
// directory w unchanged until the upgrade workflow passes.
type oldCluster struct {
	madeByPrevious
	up    upgradeRun
	w     walkthroughDir
	saved []walkthroughDir // each has a saved destroy from the original state
	tags  map[string]string
	turn  *hardwareturn.Turn
	// broken fails a check on purpose, after it ran.
	broken map[string]func(*testing.T, *oldCluster)
}

func TestAwaitActiveCluster(t *testing.T) {
	t.Parallel()
	active := &pipelineCluster{UID: "owned", State: "active"}
	updating := &pipelineCluster{UID: "owned", State: "updating"}
	for _, tc := range []struct {
		name  string
		rows  []*pipelineCluster
		limit time.Duration
		err   string
	}{
		{name: "already active", rows: []*pipelineCluster{active}},
		{name: "settles", rows: []*pipelineCluster{updating, updating, active}},
		{name: "stays updating", rows: []*pipelineCluster{updating}, limit: 20 * time.Millisecond,
			err: "blocked: the cluster is still updating after 20ms"},
		{name: "another UID", rows: []*pipelineCluster{{UID: "replacement", State: "active"}}, err: `cluster UID is "replacement", want "owned"`},
		{name: "absent", rows: []*pipelineCluster{nil}, err: "the cluster is absent"},
		{name: "failed", rows: []*pipelineCluster{{UID: "owned", State: "failed"}}, err: `blocked: the cluster can't become active from "failed"`},
		{name: "deleting", rows: []*pipelineCluster{{UID: "owned", State: "deleting"}}, err: `blocked: the cluster can't become active from "deleting"`},
		{name: "deleted", rows: []*pipelineCluster{{UID: "owned", State: "deleted"}}, err: `blocked: the cluster can't become active from "deleted"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			limit := tc.limit
			if limit == 0 {
				limit = time.Second
			}
			calls := 0
			row, err := awaitActiveCluster(t.Context(), func(context.Context) (*pipelineCluster, error) {
				next := tc.rows[min(calls, len(tc.rows)-1)]
				calls++
				return next, nil
			}, "owned", limit, time.Millisecond)
			if tc.err == "" {
				if err != nil || row == nil || row.UID != "owned" || row.State != "active" {
					t.Fatalf("got cluster %+v and error %v, want the active cluster", row, err)
				}
			} else if row != nil || err == nil || !strings.HasPrefix(err.Error(), tc.err) {
				t.Fatalf("got cluster %+v and error %v, want %q", row, err, tc.err)
			}
			if tc.limit == 0 && calls != len(tc.rows) {
				t.Errorf("read %d times, want %d", calls, len(tc.rows))
			}
		})
	}
}

// A read or a token request that hangs has to end with the wait.
func TestAwaitActiveClusterEndsAHangingRead(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// A server only notices a client that left once it has read the body.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	for name, read := range map[string]func(context.Context) (*pipelineCluster, error){
		"read": func(ctx context.Context) (*pipelineCluster, error) { <-ctx.Done(); return nil, ctx.Err() },
		"token": func(ctx context.Context) (*pipelineCluster, error) {
			_, err := mintLandscapeToken(ctx, server.URL)
			return nil, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ended := make(chan error, 1)
			go func() {
				_, err := awaitActiveCluster(t.Context(), read, "owned", 50*time.Millisecond, time.Millisecond)
				ended <- err
			}()
			select {
			case err := <-ended:
				if err == nil || !strings.HasPrefix(err.Error(), "blocked: no read of the cluster succeeded in 50ms") {
					t.Errorf("the hanging request ended the wait with %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Error("the hanging request outlasted the wait")
			}
		})
	}
}

func runOldCluster(t *testing.T, up upgradeRun, w walkthroughDir, broken map[string]func(*testing.T, *oldCluster)) {
	t.Helper()
	w.t = t
	o := &oldCluster{madeByPrevious: clusterMadeByPrevious(t, up, w), up: up, w: w, turn: hardwareturn.FromEnv(), broken: broken}
	o.tags = o.live(t).Tags
	t.Logf("the cluster has UID %s", o.madeUID)
	workflow, original := o.copyOf(t, "workflow"), o.copyOf(t, "original")
	// If the upgrade workflow fails here, the runner allocates no servers to other
	// cases.
	if !o.check(t, testmatrix.OldClusterWorkflow, func(t *testing.T) { o.workflow(t, workflow) }) {
		return
	}
	if err := o.turn.PassGate(); err != nil {
		t.Fatal(err)
	}
	// The resize waits for a server that may never come, so the original state
	// gets its token, its move, and its saved destroy before that.
	planned := o.check(t, testmatrix.OldClusterOriginal, func(t *testing.T) {
		o.restoreTags(t)
		o.moveOriginal(t, original)
	})
	resized := o.check(t, testmatrix.OldClusterResize, o.resize)
	tokened := o.check(t, testmatrix.OldClusterMove, func(t *testing.T) {
		if !resized {
			t.Fatalf("depends on %s, which failed", testmatrix.OldClusterResize)
		}
		o.moveOriginal(t, o.w)
	})
	destroyed := o.check(t, testmatrix.OldClusterDestroy, func(t *testing.T) {
		o.waitForActive(t)
		if !tokened {
			// The resize ran without a token, and nothing has set one since.
			tags := maps.Clone(o.tags)
			if tags == nil {
				tags = map[string]string{}
			}
			tags[createTokenKey] = upgradeCreateToken
			// The cleanup destroys from the state that made the cluster, and that
			// one never had a token.
			defer func() {
				if t.Failed() {
					o.restoreTags(t)
				}
			}()
			o.setTags(t, tags)
		}
		o.destroyFromNewState(t)
	})
	o.check(t, testmatrix.OldClusterOldState, func(t *testing.T) {
		if !planned {
			t.Fatalf("depends on %s, which failed", testmatrix.OldClusterOriginal)
		}
		// Otherwise this would delete the cluster itself, and pass.
		if !destroyed {
			t.Fatalf("depends on %s, which failed", testmatrix.OldClusterDestroy)
		}
		for _, w := range o.saved {
			o.destroyFromOldState(t, w)
		}
	})
}

// copyOf copies the directory that made the cluster, with its state.
func (o *oldCluster) copyOf(t *testing.T, name string) walkthroughDir {
	t.Helper()
	copied := o.w
	copied.dir = filepath.Join(t.TempDir(), name)
	if err := os.CopyFS(copied.dir, os.DirFS(o.w.dir)); err != nil {
		t.Fatal(err)
	}
	return copied
}

func (o *oldCluster) check(t *testing.T, name string, run func(*testing.T)) bool {
	t.Helper()
	return t.Run(name, func(t *testing.T) {
		o.w.t = t
		run(t)
		if fail := o.broken[name]; fail != nil {
			fail(t, o)
		}
	})
}

func (o *oldCluster) live(t *testing.T) pipelineCluster {
	t.Helper()
	var row pipelineCluster
	if err := json.Unmarshal(landscapeRead(t, o.path, http.StatusOK), &row); err != nil {
		t.Fatal(err)
	}
	return row
}

// workflow uses a copy of the directory to set a create token, move the
// cluster, and adopt it after state loss. It stops before destroy.
func (o *oldCluster) workflow(t *testing.T, copied walkthroughDir) {
	copied.t = t
	made := o.madeByPrevious
	made.sizes = maps.Clone(o.sizes)
	copied.setTokenAfterUpgrade(made)
	moveAfterUpgrade(t, copied, made)
	adoptWithoutState(t, made)
}

// restoreTags takes the workflow's token off the cluster, which leaves it as
// the previous release made it.
func (o *oldCluster) restoreTags(t *testing.T) {
	t.Helper()
	o.setTags(t, o.tags)
}

// setTags replaces every tag on the cluster outside Terraform.
func (o *oldCluster) setTags(t *testing.T, tags map[string]string) {
	t.Helper()
	p := o.pipeline(t)
	p.replaceTags(o.madeUID, tags, landscapePause)
	if row := p.observe(); row.UID != o.madeUID || row.DisplayName != o.displayName {
		t.Fatalf("the cluster is %s %q, want %s %q as the previous release made it", row.UID, row.DisplayName, o.madeUID, o.displayName)
	}
}

// pipeline reads and writes the cluster for the harness, outside Terraform.
func (o *oldCluster) pipeline(t *testing.T) *pipelineRun {
	t.Helper()
	return landscapeCluster(t, o.path, newPipelineRecorder(t, os.Getenv(provider.EnvVar("ENDPOINT"))))
}

// landscapeCluster reads and writes the cluster at path through a recorder, with
// the credential the walkthroughs use.
func landscapeCluster(t *testing.T, path string, recorder *pipelineRecorder) *pipelineRun {
	t.Helper()
	p := &pipelineRun{cliRun: &cliRun{t: t}, path: path, recorder: recorder}
	p.mintToken = func(ctx context.Context) (string, error) {
		return mintLandscapeToken(ctx, os.Getenv(provider.EnvVar("ENDPOINT")))
	}
	return p
}

func (o *oldCluster) resize(t *testing.T) {
	o.restoreTags(t)
	if err := o.turn.Grow(t.Context()); err != nil {
		t.Fatal(err)
	}
	initial := o.sizes[o.pool]
	o.w.resizeWithoutToken(o.madeByPrevious, o.up.landscape != landscapeKind)
	if o.sizes[o.pool] == initial {
		if err := o.turn.Shrink(); err != nil {
			t.Fatal(err)
		}
	}
}

// moveOriginal sets the token and moves the cluster in the state that made it,
// then saves a destroy from there.
func (o *oldCluster) moveOriginal(t *testing.T, from walkthroughDir) {
	from.t = t
	from.setTokenAfterUpgrade(o.madeByPrevious)
	moved, recorder, to := adoptMovedAfterUpgrade(t, from, o.madeByPrevious)
	moved.run("plan", "-input=false", "-destroy", "-out=destroy.plan")
	var changed []string
	for _, rc := range moved.plan("destroy.plan").ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			changed = append(changed, rc.Address+" "+joinActions(rc.Change.Actions))
		}
	}
	if !slices.Equal(changed, []string{to + " delete"}) {
		t.Fatalf("the saved destroy changes %q, want only %s", changed, to)
	}
	if writes := recorder.writesSince(0); len(writes) != 0 {
		t.Fatalf("the move and the saved destroy sent cluster writes: %v", writes)
	}
	// The recorder stops after this check. Cleanup must still run destroy from this
	// directory if the cluster is gone. An adopt-only configuration would reject
	// that destroy.
	direct := provider.EnvVar("ENDPOINT")
	moved.env = append(slices.Clip(moved.env), direct+"="+os.Getenv(direct))
	moved.edit("main.tf", func(s string) (string, error) {
		return strings.Replace(s, "adopt_only = true", "adopt_only = false", 1), nil
	})
	o.saved = append(o.saved, moved)
}

// waitForActive gives a resize that outlasted its own limit time to settle.
func (o *oldCluster) waitForActive(t *testing.T) {
	t.Helper()
	p := o.pipeline(t)
	limit := 20 * time.Second
	if o.up.landscape != landscapeFake {
		limit = time.Until(pipelineDeadline(t)).Round(time.Second)
	}
	pause := landscapePause
	if o.up.landscape == landscapeHardware {
		pause = 15 * time.Second
	}
	if _, err := awaitActiveCluster(t.Context(), p.readUntilDeadline, o.madeUID, limit, pause); err != nil {
		t.Fatal(err)
	}
}

// awaitActiveCluster waits up to limit for the cluster to settle after an earlier
// check that may have left it unfinished. Its reads end with the limit too.
func awaitActiveCluster(ctx context.Context, read func(context.Context) (*pipelineCluster, error), uid string, limit, pause time.Duration) (*pipelineCluster, error) {
	waiting, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	last := ""
	for {
		row, err := read(waiting)
		if err == nil {
			var settled bool
			switch settled, err = settledActive(row, uid); {
			case err != nil:
				return nil, err
			case settled:
				return row, nil
			}
			last = row.State
			err = waitCleanupPoll(waiting, pause)
		}
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case waiting.Err() == nil:
			return nil, fmt.Errorf("reading the cluster: %w", err)
		case last == "":
			return nil, fmt.Errorf("blocked: no read of the cluster succeeded in %s: %w", limit, err)
		default:
			return nil, fmt.Errorf("blocked: the cluster is still %s after %s. An earlier check left it unfinished, and this destroy needs an active one", last, limit)
		}
	}
}

// settledActive is whether row is the cluster with uid and active. The error says
// why it can't become that.
func settledActive(row *pipelineCluster, uid string) (bool, error) {
	switch {
	case row == nil:
		return false, fmt.Errorf("the cluster is absent, want UID %q", uid)
	case row.UID != uid:
		return false, fmt.Errorf("cluster UID is %q, want %q", row.UID, uid)
	case slices.Contains([]string{"failed", "deleting", "deleted"}, row.State):
		return false, fmt.Errorf("blocked: the cluster can't become active from %q", row.State)
	}
	return row.State == "active", nil
}

// destroyFromNewState performs the cluster's only deletion, using the recovered
// state.
func (o *oldCluster) destroyFromNewState(t *testing.T) {
	// A failed check may have left another size or token.
	sizes, err := poolCounts(landscapeRead(t, o.path, http.StatusOK))
	if err != nil {
		t.Fatal(err)
	}
	made := o.madeByPrevious
	made.sizes = sizes
	p := adoptWithoutState(t, made)
	start := p.recorder.mark()
	p.apply("destroy")
	p.confirmDestroyed(o.madeUID, start)
	p.requireNoManagedState()
	p.requireWrites(0, "destroy write sequence", pipelineRequest{method: http.MethodDelete, path: o.path, status: http.StatusNoContent})
	t.Logf("destroyed from the new state: the apply saw %s gone", o.path)
}

// destroyFromOldState applies the destroy plan saved in the original state. The
// cluster is already gone, so the plan should only remove its state entry.
// Block writes because another cluster may have reused the name.
func (o *oldCluster) destroyFromOldState(t *testing.T, w walkthroughDir) {
	t.Helper()
	w.t = t
	endpointKey := provider.EnvVar("ENDPOINT")
	recorder := newPipelineRecorder(t, os.Getenv(endpointKey))
	recorder.refuseWrites()
	w.env = append(slices.Clip(w.env), endpointKey+"="+recorder.endpoint)
	_, err := w.try("apply", "-input=false", "destroy.plan")
	requireNoReplayWrites(t, recorder, "the saved destroy")
	if err != nil {
		t.Fatalf("%s: %v", w.name, err)
	}
	landscapeCluster(t, o.path, recorder).confirmDestroyed(o.madeUID, 0)
	state, err := w.try("state", "list")
	requireNoReplayWrites(t, recorder, "the state list")
	if err != nil {
		t.Fatalf("%s: %v", w.name, err)
	}
	if strings.Contains(string(state), clusterType+".") {
		t.Fatalf("the original state still holds the cluster after its saved destroy:\n%s", state)
	}
}

func requireNoReplayWrites(t *testing.T, recorder *pipelineRecorder, step string) {
	t.Helper()
	var writes []pipelineRequest
	for _, row := range recorder.snapshot() {
		if pipelineWrite(row.method, row.path) {
			writes = append(writes, row)
		}
	}
	if len(writes) != 0 {
		t.Fatalf("%s sent writes: %v", step, writes)
	}
}
