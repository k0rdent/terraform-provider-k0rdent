package realapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// clearedTaintNode stubs kubectl for one Node with a startup taint. BACK
// controls when the platform restores the taint after a client clears it.
// The "phase" file records `before`, `running`, or `reached`.
const clearedTaintNode = `
cd "$WORKLOAD_TEST_DIR"
phase=$(cat phase)
if [ "$3" = replace ]; then
  [ "$BACK" = refuse-edit ] && { echo 'Error from server (Forbidden)' >&2; exit 1; }
  cat > sent.json
  grep -q walkthrough.example.com/startup sent.json || printf gone > taint
  [ "$BACK" = at-once ] && printf here > taint
  exit 0
fi
[ "$BACK" = unreadable ] && { echo 'connection refused' >&2; exit 1; }
printf x >> "$phase.attempts"
if [ "$MISS_PHASE" = "$phase" ] && [ "$(cat taint)" = gone ]; then
  echo 'connection refused' >&2
  exit 1
fi
[ "$BACK" = expires ] && [ "$phase" = running ] && [ "$(cat "${1#--kubeconfig=}")" = token-1 ] && { touch expired; echo 'Error from server (Unauthorized)' >&2; exit 1; }
[ "$BACK" = "$phase" ] && printf here > taint
[ "$BACK" = brief ] && [ "$phase" = running ] && { printf seen > brief; extra=here; }
uid=worker-uid
[ "$BACK" = replaced ] && [ "$phase" = running ] && uid=other-uid
pool=worker
[ "$phase" = reached ] && pool=worker-updated
[ "$BACK" = brief ] && pool=worker-updated
[ "$MISS_PHASE" = change ] && pool=worker
[ "$BACK" = after-reached ] && [ "$phase" = running ] && pool=worker-updated
[ "$BACK" = after-reached ] && [ "$phase" = reached ] && { pool=worker; printf here > taint; }
taints=''
[ "$(cat taint)$extra" = gone ] || taints=',{"key":"walkthrough.example.com/startup","value":"pending","effect":"PreferNoSchedule"}'
[ "$START" = gone ] && taints=''
printf x >> "$phase.reads"
printf '{"metadata":{"name":"worker","uid":"%s"},"spec":{"taints":[{"key":"` + walkthroughPoolKey + `","value":"%s","effect":"PreferNoSchedule"}%s]}}' "$uid" "$pool" "$taints"
`

func TestAClearedTaintHasToStayAwayAcrossThePoolChange(t *testing.T) {
	for _, tc := range []struct {
		name, back, start string
		result, says      string
		fetches           int32
	}{
		{"stays away", "never", "here", "PASS", "was absent from Node worker", 1},
		{"back before Terraform starts", "at-once", "here", PlatformResult, ClearedTaintPutBack, 1},
		{"back before the change reaches the Node", "running", "here", PlatformResult, ClearedTaintUnproven, 1},
		{"back with the change", "reached", "here", "FAIL", "when the pool change had reached the Node", 1},
		{"back only while the change runs", "brief", "here", "FAIL", "when the pool change had reached the Node", 1},
		{"joined without it", "never", "gone", "", "joined without", 1},
		{"Node replaced", "replaced", "here", PlatformResult, "the Node was replaced", 1},
		{"Node unreadable", "unreadable", "here", PlatformResult, "the Node couldn't be read", 1},
		{"edit refused", "refuse-edit", "here", PlatformResult, "the taint couldn't be cleared", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := clearedTaintDir(t, tc.back, tc.start)
			var fetches atomic.Int32
			w, err := runClearedTaint(t, dir, workloadTestNodes(t, dir, &fetches))
			if failed := tc.result == "FAIL" || tc.result == ""; (err != nil) != failed || failed && !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("got %v, want an error = %t with %q", err, failed, tc.says)
			}
			if got := fetches.Load(); got != tc.fetches {
				t.Errorf("fetched %d kubeconfigs, want %d", got, tc.fetches)
			}
			if tc.result == "" {
				return
			}
			results := readText(w.hw.results)
			if !strings.Contains(results, resultText(tc.result, "real/"+ClearedTaintStep, "")) || !strings.Contains(results, tc.says) {
				t.Errorf("want %s and %q in the results:\n%s", tc.result, tc.says, results)
			}
			if got := hardwareStepsPassed(w.hw.o, w.hw.dir, w.hw.results); got == (tc.result == "FAIL") {
				t.Errorf("the hardware steps passed = %t with result %s", got, tc.result)
			}
		})
	}
}

func TestClearedTaintNeedsObservationsInEveryPhase(t *testing.T) {
	for _, tc := range []struct{ miss, back, result string }{
		{"before", "never", PlatformResult},
		{"running", "never", PlatformResult},
		{"reached", "never", PlatformResult},
		{"change", "never", PlatformResult},
		{"none", "never", "PASS"},
		{"none", "after-reached", "FAIL"},
	} {
		t.Run(tc.miss+"/"+tc.back, func(t *testing.T) {
			dir := clearedTaintDir(t, tc.back, "here")
			t.Setenv("MISS_PHASE", tc.miss)
			w := poolUpdateTestRun(t, hwReal)
			c := &clearedTaint{
				nodes: walkthroughNodes{runner: w.runner, worker: "worker"},
				uid:   "worker-uid", window: 100 * time.Millisecond, interval: 5 * time.Millisecond,
			}
			c.config.path = filepath.Join(dir, "kubeconfig")
			t.Cleanup(c.close)
			if err := c.clear(t.Context()); err != nil {
				t.Fatal(err)
			}
			clearedTaintPhase(t, dir, "running")
			c.keepWatching(t.Context())
			awaitClearedTaintRead(t, dir, c)
			c.settle()
			clearedTaintPhase(t, dir, "reached")
			err := c.finish(t.Context())
			results := readText(w.hw.results)
			if (err != nil) != (tc.result == "FAIL") ||
				!strings.Contains(results, resultText(tc.result, "real/"+ClearedTaintStep, "")) ||
				tc.result == PlatformResult && !strings.Contains(results, ClearedTaintUnproven) {
				t.Errorf("want %s, got %v and %s", tc.result, err, strconv.Quote(results))
			}
		})
	}
}

// A platform that refuses the kubeconfig, for its token limit or anything else,
// gets one request in half a minute and doesn't fail the run.
func TestTheClearedTaintWatchKeepsToTheTokenLimit(t *testing.T) {
	dir := clearedTaintDir(t, "never", "here")
	var fetches atomic.Int32
	w, err := runClearedTaint(t, dir, workloadTestNodesWith(t, dir, func(rw http.ResponseWriter) {
		fetches.Add(1)
		rw.WriteHeader(http.StatusForbidden)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := fetches.Load(); got != 1 {
		t.Errorf("asked for %d kubeconfigs, want 1", got)
	}
	if results := readText(w.hw.results); !strings.Contains(results, ClearedTaintUnproven) || !strings.Contains(results, "HTTP 403") {
		t.Errorf("the result doesn't name the refusal:\n%s", results)
	}
}

func TestTheClearedTaintWatchRenewsARefusedKubeconfig(t *testing.T) {
	dir := clearedTaintDir(t, "expires", "here")
	var fetches atomic.Int32
	n := workloadTestNodes(t, dir, &fetches)
	c := clearedTaintWatchOf(t, &n)
	t.Cleanup(c.close)
	if err := c.clear(t.Context()); err != nil {
		t.Fatal(err)
	}
	clearedTaintPhase(t, dir, "running")
	c.read(t.Context())
	c.read(t.Context())
	if got := fetches.Load(); got != 1 {
		t.Errorf("fetched %d kubeconfigs right after the refusal, want 1", got)
	}
	c.fetched = c.fetched.Add(-clearedTaintFetch)
	reads := c.reads
	if c.read(t.Context()); c.reads != reads+1 || fetches.Load() != 2 {
		t.Errorf("%d good reads after the renewal and %d kubeconfigs, want %d and 2", c.reads, fetches.Load(), reads+1)
	}
}

func TestALongGapLeavesTheClearedTaintUnproven(t *testing.T) {
	dir := clearedTaintDir(t, "never", "here")
	if err := os.WriteFile(filepath.Join(dir, "taint"), []byte("gone"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := poolUpdateTestRun(t, hwReal)
	c := &clearedTaint{nodes: walkthroughNodes{runner: w.runner, worker: "worker"}, uid: "worker-uid",
		window: time.Millisecond, interval: time.Millisecond, seen: time.Now(), gap: clearedTaintGap + time.Second}
	c.config.path = filepath.Join(dir, "taint")
	if err := c.finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if results := readText(w.hw.results); !strings.Contains(results, ClearedTaintUnproven) || !strings.Contains(results, "wasn't read for") {
		t.Errorf("a gap of more than a minute counted as proof:\n%s", results)
	}
}

func clearedTaintDir(t *testing.T, back, start string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WORKLOAD_TEST_DIR", dir)
	t.Setenv("BACK", back)
	t.Setenv("START", start)
	t.Setenv("REAL_API_NODE_WAIT", "4")
	if err := os.WriteFile(filepath.Join(dir, "taint"), []byte("here"), 0o600); err != nil {
		t.Fatal(err)
	}
	clearedTaintPhase(t, dir, "before")
	kubectlScript(t, clearedTaintNode)
	return dir
}

func clearedTaintPhase(t *testing.T, dir, phase string) {
	t.Helper()
	next := filepath.Join(dir, "phase.next")
	if err := os.WriteFile(next, []byte(phase), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, filepath.Join(dir, "phase")); err != nil {
		t.Fatal(err)
	}
}

func clearedTaintWatchOf(t *testing.T, n *walkthroughNodes) *clearedTaint {
	t.Helper()
	w := poolUpdateTestRun(t, hwReal)
	w.runner.env = n.runner.env
	n.runner = w.runner
	return n.watchClearedTaint("cluster")
}

// awaitClearedTaintRead waits until the watch has tried to read the Node once
// while the change runs, or is over. A second try starts only after the first
// one ended.
func awaitClearedTaintRead(t *testing.T, dir string, c *clearedTaint) {
	t.Helper()
	if c.cancel == nil {
		return
	}
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for len(readText(filepath.Join(dir, "running.attempts"))) < 2 {
		select {
		case <-c.done:
			return
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		case <-poll.C:
		}
	}
}

// runClearedTaint takes the watch through a pool change that runs until the
// watch has tried to read the Node.
func runClearedTaint(t *testing.T, dir string, n walkthroughNodes) (walkthroughRun, error) {
	t.Helper()
	w := poolUpdateTestRun(t, hwReal)
	w.runner.env = n.runner.env
	n.runner = w.runner
	c := n.watchClearedTaint("cluster")
	defer checkNoKubeconfigs(t, dir)
	defer c.close()
	if err := c.clear(t.Context()); err != nil {
		return w, err
	}
	if sent := readText(filepath.Join(dir, "sent.json")); sent != "" && !strings.Contains(sent, walkthroughPoolKey) {
		t.Errorf("clearing the taint dropped another one: %s", sent)
	}
	clearedTaintPhase(t, dir, "running")
	c.keepWatching(t.Context())
	awaitClearedTaintRead(t, dir, c)
	clearedTaintPhase(t, dir, "reached")
	return w, c.finish(t.Context())
}
