package realapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func TestPoolUpdatePollsUntilExistingWorkerUpdates(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKLOAD_TEST_DIR", dir)
	t.Setenv("REAL_API_NODE_WAIT", "20")
	kubectlScript(t, `
if [ -f "$WORKLOAD_TEST_DIR/listed" ]; then
  value=worker-updated
else
  touch "$WORKLOAD_TEST_DIR/listed"
  value=worker
fi
printf '{"items":[{"metadata":{"name":"worker","uid":"worker-uid","labels":{"`+walkthroughPoolKey+`":"%s"}},"spec":{"taints":[{"key":"`+walkthroughPoolKey+`","value":"%s","effect":"PreferNoSchedule"}]}}]}' "$value" "$value"
`)
	var reads atomic.Int32
	nodes := workloadTestNodes(t, dir, &reads)
	pools := map[string]*walkthroughPool{"workers": {Count: 1, Value: "worker-updated"}}
	if err := nodes.check(t.Context(), "cluster", "update", pools); err != nil {
		t.Fatal(err)
	}
	if !nodes.updated {
		t.Fatal("update check stopped at the first list; the next list had the updated label and taint")
	}
}

func TestPoolUpdateDoesNotCountReplacementDuringPolling(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REAL_API_NODE_WAIT", "3")
	kubectlScript(t, `
printf '{"items":[{"metadata":{"name":"worker","uid":"replacement","labels":{"`+walkthroughPoolKey+`":"worker-updated"}},"spec":{"taints":[{"key":"`+walkthroughPoolKey+`","value":"worker-updated","effect":"PreferNoSchedule"}]}}]}'
`)
	var reads atomic.Int32
	nodes := workloadTestNodes(t, dir, &reads)
	pools := map[string]*walkthroughPool{"workers": {Count: 1, Value: "worker-updated"}}
	if err := nodes.check(t.Context(), "cluster", "update", pools); err == nil || !strings.Contains(err.Error(), poolUpdateUnobserved) {
		t.Fatalf("timed-out update: %v", err)
	}
	if nodes.updated {
		t.Fatal("a replacement worker was counted as an in-place update")
	}
}

func TestPoolUpdateDeterminesWhetherHardwareStepsPassed(t *testing.T) {
	for _, tc := range []struct {
		name, uid, label, taint string
		updated                 bool
	}{
		{"old registration", "first", "worker", "worker", false},
		{"label only", "first", "worker-updated", "worker", false},
		{"taint only", "first", "worker", "worker-updated", false},
		{"replacement", "second", "worker-updated", "worker-updated", false},
		{"running worker updated", "first", "worker-updated", "worker-updated", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := poolUpdateTestRun(t, hwReal)
			n := walkthroughNodes{seen: map[string]string{"first": "worker"}}
			var node walkthroughNode
			node.Metadata.Name, node.Metadata.UID = "worker", tc.uid
			node.Metadata.Labels = map[string]string{walkthroughPoolKey: tc.label}
			node.Spec.Taints = []walkthroughTaint{walkthroughPoolTaint(tc.taint)}
			pools := map[string]*walkthroughPool{"workers": {Count: 1, Value: "worker-updated"}}
			if err := n.observeNodes("update", []walkthroughNode{node}, pools); err != nil {
				t.Fatal(err)
			}
			err := w.recordPoolNodes(fullEverything+"-pool-update-nodes", "update", &n)
			if (err == nil) != tc.updated {
				t.Errorf("update step error = %v, updated = %t", err, tc.updated)
			}
			if got := hardwareStepsPassed(w.hw.o, w.hw.dir, w.hw.results); got != tc.updated {
				t.Errorf("hardwareStepsPassed = %t, want %t; results:\n%s", got, tc.updated, readText(w.hw.results))
			}
			want := "FAIL  real/full-everything-pool-update-nodes"
			if tc.updated {
				want = "PASS  real/full-everything-pool-update-nodes"
			}
			if results := readText(w.hw.results); !strings.Contains(results, want) || (!tc.updated && !strings.Contains(results, poolUpdateUnobserved)) {
				t.Errorf("missing %q in results:\n%s", want, results)
			}
		})
	}
}

func TestFakePoolUpdateFailureLeavesHardwareRecordReasonUnset(t *testing.T) {
	w := poolUpdateTestRun(t, hwFake)
	if err := w.recordPoolNodes(fullEverything+"-pool-update-nodes", "update", &walkthroughNodes{}); err == nil {
		t.Fatal("the fake update step passed without observing the update")
	}
	if reason := w.hw.poolUpdateFailure; reason != "" {
		t.Errorf("fake update set the real hardware record failure reason: %s", reason)
	}
}

func poolUpdateTestRun(t *testing.T, mode side) walkthroughRun {
	t.Helper()
	dir := t.TempDir()
	results := filepath.Join(dir, "results.txt")
	for _, side := range []string{"fake", "real"} {
		journal := filepath.Join(dir, side)
		if err := os.Mkdir(journal, 0o700); err != nil {
			t.Fatal(err)
		}
		appendLine(filepath.Join(journal, "steps"), "full-everything-apply 0")
	}
	appendLine(results, "PASS  walkthroughs")
	o := newOutput(io.Discard, io.Discard)
	hw := &hwRun{dir: dir, results: results, o: o}
	side := "real"
	if mode == hwFake {
		side = "fake"
	}
	return walkthroughRun{runner: &tfRun{dir: filepath.Join(dir, side), results: results, o: o}, mode: mode, hw: hw}
}

func TestNodeUpdateAcceptsReplacementAndNewRegistration(t *testing.T) {
	n := walkthroughNodes{}
	add := func(uid, label string) walkthroughNode {
		var node walkthroughNode
		node.Metadata.Name, node.Metadata.UID = uid, uid
		node.Metadata.Labels = map[string]string{walkthroughPoolKey: label}
		node.Spec.Taints = []walkthroughTaint{walkthroughPoolTaint(label)}
		return node
	}
	pool := &walkthroughPool{Count: 1, Value: "worker"}
	pools := map[string]*walkthroughPool{"workers": pool}
	if err := n.observeNodes("create", []walkthroughNode{add("first", "worker")}, pools); err != nil {
		t.Fatal(err)
	}
	pool.Value = "worker-updated"
	if err := n.observeNodes("update", []walkthroughNode{add("first", "worker")}, pools); err != nil {
		t.Fatalf("the existing Node may keep its registration metadata: %v", err)
	}
	mixed := add("first", "worker-updated")
	mixed.Spec.Taints = []walkthroughTaint{walkthroughPoolTaint("worker")}
	if err := n.observeNodes("update", []walkthroughNode{mixed}, pools); err != nil {
		t.Fatalf("an existing Node can pick up only the label: %v", err)
	}
	if err := n.observeNodes("update", []walkthroughNode{add("replacement", "worker-updated")}, pools); err != nil {
		t.Fatalf("a replacement Node with updated metadata should pass: %v", err)
	}
	pool.Count++
	if err := n.observeNodes("grow", []walkthroughNode{add("replacement", "worker-updated"), add("new", "worker")}, pools); err == nil {
		t.Fatal("a new Node registered stale metadata")
	}
	if err := n.observeNodes("grow", []walkthroughNode{add("replacement", "worker-updated"), add("new", "worker-updated")}, pools); err != nil {
		t.Fatal(err)
	}
}

func TestWorkloadKubectlClassifiesAndRedactsStderr(t *testing.T) {
	const secret = "Bearer secret-from-the-credential-helper"
	kubectlScript(t, `printf '%s\n' 'Error from server (Forbidden): `+secret+`' >&2
exit 1`)
	_, err := workloadKubectl(t.Context(), "config", "get", nodesPath, nil)
	if err == nil || !strings.Contains(err.Error(), "Forbidden") || !strings.Contains(err.Error(), "RBAC") || strings.Contains(err.Error(), secret) {
		t.Fatalf("kubectl error = %v, want safe Forbidden cause and RBAC next step", err)
	}
}

func TestNodeLocalTaintRetriesConflictAndRefreshesAccess(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKLOAD_TEST_DIR", dir)
	kubectlScript(t, `
config=${1#--kubeconfig=}
token=$(cat "$config")
case "$3/$token" in
  get/token-1|get/token-3) taints='[]' ;;
  get/token-2) taints='[{"key":"walkthrough.example.com/external","value":"node-only","effect":"PreferNoSchedule"}]' ;;
  replace/token-1)
    cat > "$WORKLOAD_TEST_DIR/add.json"
    if [ ! -f "$WORKLOAD_TEST_DIR/conflict" ]; then
      touch "$WORKLOAD_TEST_DIR/conflict"
      echo 'Error from server (Conflict)' >&2
      exit 1
    fi
    exit 0 ;;
  replace/token-3) cat > "$WORKLOAD_TEST_DIR/cleanup.json"; exit 0 ;;
  *) echo 'Error from server (Unauthorized)' >&2; exit 1 ;;
esac
printf '{"metadata":{"name":"worker","uid":"worker-uid","resourceVersion":"2"},"spec":{"taints":%s}}' "$taints"
`)
	var reads atomic.Int32
	n := workloadTestNodes(t, dir, &reads)
	err := n.withNodeLocalTaint(t.Context(), "cluster", func() error {
		checkNoKubeconfigs(t, dir)
		if reads.Load() != 1 {
			t.Errorf("downloaded %d configs before the plan, want one", reads.Load())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 3 {
		t.Errorf("downloaded %d configs, want update, verify, and cleanup", reads.Load())
	}
	add, cleanup := readText(filepath.Join(dir, "add.json")), readText(filepath.Join(dir, "cleanup.json"))
	if !strings.Contains(add, nodeLocalTaint.Key) || cleanup == "" || strings.Contains(cleanup, nodeLocalTaint.Key) {
		t.Errorf("Node replacements did not add then remove the test taint: %s / %s", add, cleanup)
	}
	checkNoKubeconfigs(t, dir)
}

func TestNodeLocalTaintMustSurviveTheEmptyPlan(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKLOAD_TEST_DIR", dir)
	kubectlScript(t, `
config=${1#--kubeconfig=}
token=$(cat "$config")
case "$3/$token" in
  get/token-1|get/token-3) ;;
  get/token-2) [ -f "$WORKLOAD_TEST_DIR/plan-ran" ] || exit 1 ;;
  replace/token-1) cat > "$WORKLOAD_TEST_DIR/add.json"; exit 0 ;;
  replace/token-3) cat > "$WORKLOAD_TEST_DIR/cleanup.json"; exit 0 ;;
  *) exit 1 ;;
esac
printf '{"metadata":{"name":"worker","uid":"worker-uid","resourceVersion":"2"},"spec":{"taints":[]}}'
`)
	var reads atomic.Int32
	n := workloadTestNodes(t, dir, &reads)
	err := n.withNodeLocalTaint(t.Context(), "cluster", func() error {
		if added := readText(filepath.Join(dir, "add.json")); !strings.Contains(added, nodeLocalTaint.Key) {
			t.Fatalf("plan ran without a Node-local taint: %s", added)
		}
		return os.WriteFile(filepath.Join(dir, "plan-ran"), nil, 0o600)
	})
	if err == nil || !strings.Contains(err.Error(), "did not keep the out-of-band taint through the empty plan") {
		t.Errorf("missing taint after the plan was not reported: %v", err)
	}
	if cleanup := readText(filepath.Join(dir, "cleanup.json")); cleanup == "" || strings.Contains(cleanup, nodeLocalTaint.Key) {
		t.Errorf("cleanup did not restore the Node after the failed observation: %s", cleanup)
	}
}

func workloadTestNodes(t *testing.T, dir string, reads *atomic.Int32) walkthroughNodes {
	t.Helper()
	return workloadTestNodesWith(t, dir, func(w http.ResponseWriter) {
		if _, err := fmt.Fprintf(w, "token-%d", reads.Add(1)); err != nil {
			t.Error(err)
		}
	})
}

func workloadTestNodesWith(t *testing.T, dir string, respond func(http.ResponseWriter)) walkthroughNodes {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`)
			return
		}
		respond(w)
	}))
	t.Cleanup(server.Close)
	return walkthroughNodes{dir: dir, worker: "worker", seen: map[string]string{"worker-uid": "worker"},
		runner: &tfRun{env: []string{envVar("ENDPOINT") + "=" + server.URL, envVar("CLIENT_ID") + "=fixture", envVar("CLIENT_SECRET") + "=fixture"}},
		pick:   walkthrough.Picks{Region: "local", Project: "project"}}
}

func checkNoKubeconfigs(t *testing.T, dir string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "workload-kubeconfig-*"))
	if err != nil || len(paths) != 0 {
		t.Errorf("workload kubeconfig remained after its consumer returned: %v, %v", paths, err)
	}
}

func kubectlScript(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPoolNodesRefreshesCredentialsAfterReadFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REAL_API_NODE_WAIT", "10")
	kubectlScript(t, `
config=${1#--kubeconfig=}
case "$(cat "$config")" in
  token-1) echo 'connection refused' >&2; exit 1 ;;
  token-2) printf '{"items":[{"metadata":{"name":"worker","uid":"worker-uid","labels":{"`+walkthroughPoolKey+`":"worker"}},"spec":{"taints":[{"key":"`+walkthroughPoolKey+`","value":"worker","effect":"PreferNoSchedule"}]}}]}' ;;
  *) exit 1 ;;
esac
`)
	var reads atomic.Int32
	nodes := workloadTestNodes(t, dir, &reads)
	pools := map[string]*walkthroughPool{"workers": {Count: 1, Value: "worker"}}
	if err := nodes.check(t.Context(), "cluster", "create", pools); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 {
		t.Errorf("downloaded %d configs, want two", reads.Load())
	}
	checkNoKubeconfigs(t, dir)
}

func TestPoolNodesRetriesCredentialsServer(t *testing.T) {
	for _, status := range []int{404, 408, 429, 500, 401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Setenv("REAL_API_NODE_WAIT", "7")
			kubectlScript(t, `printf '{"items":[]}'`)
			var reads atomic.Int32
			nodes := workloadTestNodesWith(t, t.TempDir(), func(w http.ResponseWriter) {
				if n := reads.Add(1); n == 1 || status == 403 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(status)
				}
			})
			err := nodes.check(t.Context(), "cluster", "create", nil)
			if status == 403 {
				if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || reads.Load() != 1 {
					t.Errorf("authorization failure: got %v after %d downloads", err, reads.Load())
				}
			} else if err != nil || reads.Load() != 2 {
				t.Errorf("temporary failure: got %v after %d downloads", err, reads.Load())
			}
		})
	}
}

// TestPoolNodesWaitsForAccessOnlySoLong checks that a new cluster can reject
// credentials briefly but fails the check if rejection continues until the
// deadline.
func TestPoolNodesWaitsForAccessOnlySoLong(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		pass         bool
	}{
		{"roles come late", `[ -f "$WORKLOAD_TEST_DIR/refused" ] || { touch "$WORKLOAD_TEST_DIR/refused"; echo 'Error from server (Forbidden)' >&2; exit 1; }
printf '{"items":[]}'`, true},
		{"refused for good", `echo 'Error from server (Unauthorized)' >&2; exit 1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("WORKLOAD_TEST_DIR", t.TempDir())
			t.Setenv("REAL_API_NODE_WAIT", "5")
			kubectlScript(t, tc.script)
			var reads atomic.Int32
			nodes := workloadTestNodes(t, dir, &reads)
			err := nodes.check(t.Context(), "cluster", "create", nil)
			if (err == nil) != tc.pass || !tc.pass && !strings.Contains(err.Error(), "Unauthorized") || reads.Load() < 2 {
				t.Errorf("got %v after %d downloads", err, reads.Load())
			}
			checkNoKubeconfigs(t, dir)
		})
	}
}
