//go:build unix

package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// heldOperation prevents the operation started by a selected write from
// finishing until the test releases it. The fake normally finishes after two
// cluster reads, so a plan could miss the running operation.
type heldOperation struct {
	t    *testing.T
	path string
	// holds picks the write to hold. With kill set, its answer never arrives.
	holds func(*http.Request) bool
	kill  bool

	mu      sync.Mutex
	armed   bool
	running bool
	reads   int // How many more reads see it running. Negative is no limit.
	row     map[string]any
	edit    func(map[string]any) // Changes the reads after it settled.
	seen    chan struct{}
	release chan struct{}

	landed  func() // Runs once, between the poll that sees it running and the one that doesn't.
	patched func() // Runs once, after the platform took a PATCH.
	later   func() // Runs once, before the read that comes after laterAt more reads.
	laterAt int
	sent    []string // Every write to the cluster, taken or not.
}

func holdOperation(t *testing.T, c *cliRun, name string, kill bool, holds func(*http.Request) bool) *heldOperation {
	t.Helper()
	h := &heldOperation{t: t, path: clusterAPIPath(name), holds: holds, kill: kill, seen: make(chan struct{}, 99), release: make(chan struct{})}
	proxyClusterRequests(t, c, h.answered, h.intercept)
	return h
}

func (h *heldOperation) intercept(w http.ResponseWriter, req *http.Request) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.Method != http.MethodGet && strings.HasPrefix(req.URL.Path, h.path) {
		h.record(req)
	}
	if !h.running && h.later != nil && req.Method == http.MethodGet && req.URL.Path == h.path {
		if h.laterAt == 0 {
			later := h.later
			h.later = nil
			later()
		}
		h.laterAt--
	}
	if !h.running || !strings.HasPrefix(req.URL.Path, h.path) {
		return false
	}
	if req.Method != http.MethodGet {
		h.running = false // A cancel or a delete reaches the fake.
		return false
	}
	if req.URL.Path != h.path || h.row == nil {
		return false
	}
	if h.reads == 0 {
		h.running = false
		if h.landed != nil {
			h.landed()
		}
		return false
	}
	h.reads--
	h.seen <- struct{}{}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(h.row); err != nil {
		h.t.Error(err)
	}
	return true
}

func (h *heldOperation) record(req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		h.t.Error(err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	h.sent = append(h.sent, strings.TrimPrefix(req.URL.Path, h.path)+string(body))
}

// scalesSince returns the bodies of scale requests sent after the first n
// writes.
func (h *heldOperation) scalesSince(n int) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var scales []string
	for _, write := range h.sent[n:] {
		if body, ok := strings.CutPrefix(write, "/scale"); ok {
			scales = append(scales, body)
		}
	}
	return scales
}

func (h *heldOperation) answered(resp *http.Response) error {
	req := resp.Request
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.armed && req.Method != http.MethodGet && (strings.HasPrefix(req.URL.Path, h.path) || createRequest(req)) && h.holds(req) && resp.StatusCode/100 == 2:
		h.armed, h.running, h.reads = false, true, -1
		if h.kill {
			h.seen <- struct{}{}
			h.mu.Unlock()
			<-h.release
			h.mu.Lock()
		}
	case h.patched != nil && req.Method == http.MethodPatch && req.URL.Path == h.path && resp.StatusCode/100 == 2:
		patched := h.patched
		h.patched = nil
		patched()
	case req.Method != http.MethodGet || req.URL.Path != h.path || resp.StatusCode != http.StatusOK:
	case h.running && h.row == nil:
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return json.Unmarshal(body, &h.row)
	case h.edit != nil:
		return editPipelineResponseBody(resp, h.edit)
	}
	return nil
}

func (h *heldOperation) settlesAfter(reads int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads = reads
}

// fails settles the operation as failed, with the cluster as it was before.
func (h *heldOperation) fails(t *testing.T) {
	t.Helper()
	untilState(t, h.path, "active")
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = false
	bound := h.row["clusterType"]
	h.edit = func(row map[string]any) {
		if row["state"] == "active" {
			row["state"], row["clusterType"], row["stateReason"], row["stateMessage"] = "failed", bound, "INTERNAL", "the step did not reconcile"
			setOperation(row, "status", "failed")
		}
	}
}

// stop applies config and stops the run while the held operation runs. how is
// a signal to the run, or 0 for the update timeout in the configuration.
func (h *heldOperation) stop(t *testing.T, c *cliRun, config string, how syscall.Signal) {
	t.Helper()
	c.write(config)
	h.mu.Lock()
	h.armed = true
	h.mu.Unlock()
	run := interruptedPost{c: c}
	run.start(t)
	defer close(h.release)
	select {
	case <-h.seen:
	case out := <-run.done:
		t.Fatalf("the apply ended before the operation started:\n%s", out)
	case <-time.After(2 * time.Minute):
		t.Fatal("the operation never started")
	}
	var out string
	if how == syscall.SIGKILL {
		out = run.kill(t)
	} else {
		if how != 0 {
			run.signal(how)
		}
		out = <-run.done
	}
	if strings.Contains(out, "Apply complete") {
		t.Fatalf("the apply wasn't stopped:\n%s", out)
	}
}

func createRequest(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, clusterCollection)
}
func upgradeRequest(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/upgrade") }
func scaleRequest(req *http.Request) bool   { return strings.HasSuffix(req.URL.Path, "/scale") }

func withUpdateTimeout(config, limit string) string {
	return formatted(strings.Replace(config, "  cluster_type ", "  timeouts {\n    update = \""+limit+"\"\n  }\n  cluster_type ", 1))
}

// stops are the ways a run ends while the platform still works on its change.
var stops = []struct {
	name string
	sig  syscall.Signal
}{{"SIGTERM", syscall.SIGTERM}, {"SIGINT", syscall.SIGINT}, {"SIGKILL", syscall.SIGKILL}, {"timeout", 0}}

// TestAccStoppedUpgrade_FinishesWithTheNextApply interrupts the first step of
// an upgrade through version 2 to version 4. The next apply must finish the
// upgrade regardless of how far the first step progressed.
func TestAccStoppedUpgrade_FinishesWithTheNextApply(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for _, how := range stops {
		for _, then := range []string{"apply", "lands during a saved plan", "lands before a saved plan", "lands before the plan", "fails", "destroy"} {
			t.Run(how.name+"/"+then, func(t *testing.T) {
				t.Parallel()
				name := strings.ToLower("stopup-" + how.name + "-" + strings.ReplaceAll(then, " ", "-"))
				c := newCLIRun(t)
				h := holdOperation(t, c, name, how.sig == syscall.SIGKILL, upgradeRequest)
				c.write(beforeTokenChange().config(name))
				c.must("apply", "-auto-approve")
				uid := fakeUID(t, clusterAPIPath(name))
				after := beforeTokenChange()
				after.version = 4
				config := after.config(name)
				if how.sig == 0 {
					h.stop(t, c, withUpdateTimeout(config, "2s"), 0)
				} else {
					h.stop(t, c, config, how.sig)
				}
				c.write(config)
				saved := filepath.Join(c.dir, "saved")
				switch then {
				case "apply":
					h.settlesAfter(6)
					c.step("apply again", 0, "", "apply", "-auto-approve")
				case "lands during a saved plan":
					c.must("plan", "-out="+saved)
					h.settlesAfter(4)
					c.step("apply the saved plan", 0, "", "apply", saved)
				case "lands before a saved plan":
					c.must("plan", "-out="+saved)
					h.settlesAfter(0)
					untilState(t, clusterAPIPath(name), "active")
					c.step("apply the saved plan", 0, "", "apply", saved)
				case "lands before the plan":
					h.settlesAfter(0)
					untilState(t, clusterAPIPath(name), "active")
					c.step("apply again", 0, "", "apply", "-auto-approve")
				case "fails":
					c.must("plan", "-out="+saved)
					h.fails(t)
					c.step("apply over the failed step", 1, "The cluster is `failed`", "apply", saved)
					c.step("apply again", 1, "The cluster is `failed`", "apply", "-auto-approve")
					c.destroysCleanly(name)
					return
				case "destroy":
					c.destroysCleanly(name)
					return
				}
				requireInferenceVersion(t, name, 4)
				c.step("plan without a refresh", 0, "No changes", "plan", "-detailed-exitcode", "-refresh=false")
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				if got := fakeUID(t, clusterAPIPath(name)); got != uid {
					t.Errorf("the cluster went from uid %s to %s", uid, got)
				}
				c.destroysCleanly(name)
			})
		}
	}
}

// The same, with other changes in the stopped apply.
func TestAccStoppedUpgrade_BesideOtherChanges(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for _, tc := range []struct {
		name   string
		holds  func(*http.Request) bool
		change func(*clusterChange)
	}{
		{"scale before it", upgradeRequest, func(s *clusterChange) { s.workers = 3 }},
		{"scale after it", upgradeRequest, func(s *clusterChange) { s.workers = 6 }},
		{"stopped at its scale", scaleRequest, func(s *clusterChange) { s.workers = 3 }},
		{"storage", upgradeRequest, func(s *clusterChange) { s.storage = 200 }},
		{"groups", upgradeRequest, func(s *clusterChange) { s.grouped = true }},
		{"token", upgradeRequest, func(s *clusterChange) { s.token = laterToken }},
		{"all", upgradeRequest, func(s *clusterChange) {
			*s = clusterChange{workers: 3, storage: 200, grouped: true, display: "after", token: laterToken}
		}},
	} {
		for _, how := range stops[1:3] {
			for _, reads := range []int{0, 5} {
				t.Run(fmt.Sprintf("%s/%s/%d", tc.name, how.name, reads), func(t *testing.T) {
					t.Parallel()
					name := strings.ToLower(fmt.Sprintf("stopmix-%s-%s-%d", strings.ReplaceAll(tc.name, " ", "-"), how.name, reads))
					c := newCLIRun(t)
					h := holdOperation(t, c, name, how.sig == syscall.SIGKILL, tc.holds)
					c.write(beforeTokenChange().config(name))
					c.must("apply", "-auto-approve")
					after := beforeTokenChange()
					tc.change(&after)
					after.version = 4
					h.stop(t, c, after.config(name), how.sig)
					saved := filepath.Join(c.dir, "saved")
					c.must("plan", "-out="+saved)
					h.settlesAfter(reads)
					c.step("apply the saved plan", 0, "", "apply", saved)
					requireInferenceVersion(t, name, 4)
					requireToken(t, name, after.token)
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
					c.destroysCleanly(name)
				})
			}
		}
	}
}

// TestAccStoppedUpgrade_StopsForSomebodyElse saves a plan during an upgrade
// step. Another caller changes the cluster after the step finishes, so applying
// the saved plan must fail.
func TestAccStoppedUpgrade_StopsForSomebodyElse(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"another size", http.MethodPost, "/scale", `{"nodePools":[{"id":"workers","nodeCount":3}]}`},
		{"other groups", http.MethodPatch, "", `{"securityGroups":["%s-sg"]}`},
		{"another version", http.MethodPost, "/upgrade", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "stopother-" + strings.ReplaceAll(tc.name, " ", "-")
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			h := holdOperation(t, c, name, false, upgradeRequest)
			c.write(beforeTokenChange().config(name))
			c.must("apply", "-auto-approve")
			after := beforeTokenChange()
			after.version = 5 // Through 2 and 4.
			h.stop(t, c, after.config(name), syscall.SIGTERM)
			saved := filepath.Join(c.dir, "saved")
			c.must("plan", "-out="+saved)
			h.settlesAfter(0)
			untilState(t, path, "active")
			body := tc.body
			if strings.Contains(body, "%s") {
				body = fmt.Sprintf(body, name)
			}
			mustSend(t, tc.method, path+tc.path, body)
			operation := untilState(t, path, "active").Operation.ExecutionID
			c.step("apply the saved plan", 1, "Cluster binding changed since the plan", "apply", saved)
			if got := rowOf(t, path).Operation.ExecutionID; got != operation {
				t.Errorf("the refused apply started operation %s", got)
			}
			// The first try can delete the group before the cluster that holds it.
			destroyUnreferenced(c)
		})
	}
}
