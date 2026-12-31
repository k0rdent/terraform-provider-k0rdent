//go:build unix

package acceptance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestAccInstanceGroup_RefusesInterruptedReplacementWithoutToken(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the replacement POST must be held against the local fake")
	const id = "acc-interrupted-replacement"
	address := instanceGroupType + ".test"
	collection := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups"
	importID := accRegion + "/" + accProject + "/" + id

	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	gate := newReplacementAdmissionGate(t, collection)
	c.addEnv("K0RDENT_ENDPOINT", gate.URL)
	adopt := ""
	write := func(cpu, gpu int, allowReplace bool) {
		c.write(fmt.Sprintf(`
resource %q "test" {
  id            = %q
  allow_replace = %t
%s  cluster_type  = %q
  node_pool = {
    cpu-workers = { size = %d }
    gpu-workers = { size = %d }
  }
}
`, instanceGroupType, id, allowReplace, adopt, "/v1/regions/"+accRegion+"/compute/cluster-types/mixed-cpu-gpu", cpu, gpu))
	}
	write(1, 1, true)
	c.must("init", "-input=false")
	c.must("apply", "-auto-approve")
	old := replacementStoredUID(t, collection+"/"+id, http.StatusOK)
	write(2, 0, true)
	mustSay(t, "replacement plan", c.must("plan", "-out=replacement.tfplan"), "1 to add, 0 to change, 1 to destroy")
	statePath := filepath.Join(c.dir, "terraform.tfstate")
	beforeApply, err := readInterruptedReplacementState(statePath, "")
	if err != nil {
		t.Fatalf("read pre-apply state: %v", err)
	}
	gate.armed.Store(true)
	out, applyErr := c.runWithCoreFirstInterruption(c.signalAfterCoreFirst(gate.held, func(cmd *exec.Cmd, coreExited <-chan struct{}) {
		killInterruptedReplacementCoreFirst(t, cmd, coreExited, nil)
	}), "apply", "-input=false", "-no-color", "replacement.tfplan")
	var exited *exec.ExitError
	if !errors.As(applyErr, &exited) {
		t.Fatalf("expected the killed apply to exit with an error, got %v:\n%s", applyErr, out)
	}
	status, ok := exited.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("apply exit status = %v, want SIGKILL", status)
	}
	logInterruptedReplacementStates(t, c.dir)
	if underOpenTofu(t) {
		retained, summary, err := readOpenTofuReplacementBinding(statePath, address)
		if err != nil {
			t.Fatalf("read interrupted OpenTofu state for %s: %v (%s)", address, err, summary)
		}
		if retained {
			mustSay(t, "retained binding", c.must("state", "show", address), old)
		} else {
			requireNoManagedState(t, c)
		}
		t.Logf("OpenTofu retained the original binding: %t", retained)
	} else {
		state, err := readInterruptedReplacementStateWithIO(statePath, "", address, beforeApply.serial, os.ReadFile)
		if err != nil {
			t.Fatalf("post-kill Terraform state for %s: %v (%s)", address, err, state.summary)
		}
		t.Logf("post-kill assertion serial=%d state=%s", state.serial, state.summary)

		requireNoManagedState(t, c)
	}
	replacementStoredUID(t, collection+"/"+id, http.StatusNotFound)
	posts := gate.posts.Load()
	mutations := gate.mutations.Load()
	if mutations == 0 {
		t.Fatal("the proxy missed the original group deletion")
	}
	gate.release()
	select {
	case code := <-gate.result:
		if code != http.StatusCreated {
			t.Fatalf("late create answered HTTP %d, want 201", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fake didn't answer the released create")
	}
	uid := replacementStoredUID(t, collection+"/"+id, http.StatusOK)
	if uid == old {
		t.Fatalf("late create reused the original UID %q", uid)
	}

	c.must("init", "-input=false")
	for _, allowReplace := range []bool{true, false} {
		write(2, 0, allowReplace)
		plan := c.must("plan")
		mustSay(t, fmt.Sprintf("retry plan with allow_replace=%t", allowReplace), plan,
			"1 to add, 0 to change, 0 to destroy", "put this line in the resource, and apply again.", adoptLine(uid))
	}
	write(2, 0, true)
	if got := gate.posts.Load(); got != posts {
		t.Fatalf("retry plans sent %d create requests", got-posts)
	}
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("retry apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "retry apply", out, "already exists", "put this line in the resource, and apply again.", adoptLine(uid))
	if got := gate.posts.Load(); got != posts {
		t.Fatalf("retry sent %d create requests, want none", got-posts)
	}
	requireNoManagedState(t, c)
	if got := replacementStoredUID(t, collection+"/"+id, http.StatusOK); got != uid {
		t.Fatalf("retry changed the replacement UID from %q to %q", uid, got)
	}
	if got := gate.mutations.Load(); got != mutations {
		t.Fatalf("retry sent %d other writes before import", got-mutations)
	}

	// Following the advice recovers the group. An import still does too.
	adopt = "  " + adoptLine(uid) + "\n"
	write(2, 0, true)
	mustSay(t, "apply with the UID", c.must("apply", "-auto-approve"), "1 added, 0 changed, 0 destroyed")
	c.step("plan after the takeover", 0, "No changes", "plan", "-detailed-exitcode")
	mustSay(t, "adopted state", c.must("state", "show", address), uid)
	if got := gate.mutations.Load(); got != mutations || gate.posts.Load() != posts {
		t.Fatalf("the takeover sent %d writes and %d creates, want none", got-mutations, gate.posts.Load()-posts)
	}
	adopt = ""
	write(2, 0, true)
	c.step("remove adopt_uid", 0, "0 added, 1 changed, 0 destroyed", "apply", "-auto-approve")
	if got := gate.mutations.Load(); got != mutations || gate.posts.Load() != posts {
		t.Fatalf("removing adopt_uid sent %d writes and %d creates, want none", got-mutations, gate.posts.Load()-posts)
	}
	c.must("state", "rm", address)
	c.must("import", address, importID)
	c.destroyOnCleanup()
	mustSay(t, "imported state", c.must("state", "show", address), uid)
	c.must("apply", "-auto-approve")
	if got := replacementStoredUID(t, collection+"/"+id, http.StatusOK); got != uid {
		t.Fatalf("apply after import changed the replacement UID from %q to %q", uid, got)
	}
	mustSay(t, "settled plan", c.must("plan", "-detailed-exitcode"), "No changes.")
}

type replacementAdmissionGate struct {
	URL       string
	armed     atomic.Bool
	posts     atomic.Int32
	mutations atomic.Int32
	lists     atomic.Int32
	held      chan struct{}
	release   func()
	result    chan int
}

func newReplacementAdmissionGate(t *testing.T, collection string) *replacementAdmissionGate {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	admit := make(chan struct{})
	g := &replacementAdmissionGate{
		held: make(chan struct{}), release: sync.OnceFunc(func() { close(admit) }), result: make(chan int, 1),
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		create := r.Method == http.MethodPost && r.URL.Path == collection
		groupPath := r.URL.Path == collection || strings.HasPrefix(r.URL.Path, collection+"/")
		if groupPath && !create && r.Method != http.MethodGet && r.Method != http.MethodHead {
			g.mutations.Add(1)
		}
		if r.Method == http.MethodGet && r.URL.Path == collection {
			g.lists.Add(1)
		}
		if !create {
			proxy.ServeHTTP(w, r)
			return
		}
		g.posts.Add(1)
		if !g.armed.CompareAndSwap(true, false) {
			proxy.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r = r.Clone(t.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		t.Logf("replacement admission event=gate.held time=%s collection=%q", interruptedReplacementLogTime(), collection)
		close(g.held)
		<-admit
		reply := httptest.NewRecorder()
		proxy.ServeHTTP(reply, r)
		g.result <- reply.Code
	}))
	g.URL = server.URL
	t.Cleanup(server.Close)
	t.Cleanup(g.release)
	return g
}

func replacementStoredUID(t *testing.T, path string, want int) string {
	t.Helper()
	status, body, err := readFakeStore(path)
	if err != nil || status != want {
		t.Fatalf("read replacement at %s: HTTP %d, want %d (%v)", path, status, want, err)
	}
	if want == http.StatusNotFound {
		return ""
	}
	var object struct {
		UID string `json:"uid"`
	}
	if err := json.Unmarshal(body, &object); err != nil || object.UID == "" {
		t.Fatalf("missing replacement UID at %s: %v", path, err)
	}
	return object.UID
}
