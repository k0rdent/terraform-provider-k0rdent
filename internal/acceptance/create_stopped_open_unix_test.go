//go:build unix

package acceptance

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// stoppedKinds are kinds whose object can show who made it, each without and
// with a `create_token`.
func stoppedKinds() []unreadKind {
	var out []unreadKind
	for _, kind := range unreadKinds() {
		if !slices.Contains([]string{"network", "subnet", "cluster", "file-store"}, kind.name) {
			continue
		}
		out = append(out, kind)
		kind.config = strings.Replace(kind.config, "\" \"it\" {\n", "\" \"it\" {\n  create_token = \"stopped-create-NAME\"\n", 1)
		kind.name += "-token"
		out = append(out, kind)
	}
	return out
}

func stoppedAddress(kind unreadKind) string {
	kind.name = strings.TrimSuffix(kind.name, "-token")
	return "k0rdent_" + kindType(kind) + ".it"
}

// withArguments adds arguments to the resource that the stop is about.
func withArguments(config, arguments string) string {
	return strings.Replace(config, "\" \"it\" {\n", "\" \"it\" {\n"+arguments, 1)
}

// openCreate is one create whose outcome is open when the run ends.
type openCreate struct {
	c                 *cliRun
	u                 *unreadCreate
	kind              unreadKind
	beside, besideUID string
	config, out       string
}

// requireRecorded checks that the row holds the one object that was made, and
// that the next apply and the destroy go through without touching another one.
func (s openCreate) requireRecorded(t *testing.T) {
	t.Helper()
	path := requireOneCreate(t, s.u, 0)
	uid := fakeUID(t, path)
	address := stoppedAddress(s.kind)
	if got := s.c.heldUID(address); got != uid {
		t.Errorf("the row holds UID %q, want %q:\n%s", got, uid, s.out)
	}
	s.c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
	s.c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	requireOneCreate(t, s.u, 0)
	if got := s.c.heldUID(address); got != uid {
		t.Errorf("after the next apply the row holds UID %q, want %q", got, uid)
	}
	s.requireDestroyed(t, path)
}

func (s openCreate) requireDestroyed(t *testing.T, path string) {
	t.Helper()
	if got := fakeUID(t, s.beside); got != s.besideUID {
		t.Error("the network beside it was replaced")
	}
	s.c.step("destroy", 0, "", "destroy", "-auto-approve")
	if status, _, err := readFake(path); err != nil || status != http.StatusNotFound {
		t.Errorf("after the destroy %s answers %d %v, want 404", path, status, err)
	}
}

func holdRequest(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(20 * time.Second):
	}
}

// The create landed, its answer doesn't identify the object, and the run is
// cancelled during the first read after it.
func TestAccCancel_CreateLeftOpenIsReadBack(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes a create's answer and holds the read after it")
	for how, spoil := range map[string]func(*http.Response) error{
		"dropped": dropAnswer,
		"garbled": spoiledAnswers()["garbled"],
		"504": func(r *http.Response) error {
			return rewriteResponse(r, http.StatusGatewayTimeout, map[string]any{"message": "upstream timed out"})
		},
	} {
		for _, kind := range stoppedKinds() {
			t.Run(kind.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("open", kind.name, how)
				s := openCreate{kind: kind, beside: projectAPIPath("/networking/networks/" + name + "-beside")}
				s.c, _, s.config = newBesideRun(t, kind, name)
				s.besideUID = fakeUID(t, s.beside)
				reached := make(chan struct{}, 9)
				var held atomic.Bool
				s.u = &unreadCreate{collection: kind.collection, spoil: spoil}
				proxyClusterRequests(t, s.c, s.u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
					if _, path, _ := s.u.seen(); r.Method == http.MethodGet && path != "" && r.URL.Path == path && held.CompareAndSwap(false, true) {
						reached <- struct{}{}
						holdRequest(r)
					}
					return false
				})
				s.c.write(s.config)
				s.stop(t, reached, syscall.SIGINT)
				s.requireRecorded(t)
			})
		}
	}
}

// stop runs an apply, sends the signal once reached fires, and keeps the output.
func (s *openCreate) stop(t *testing.T, reached <-chan struct{}, signal syscall.Signal) {
	t.Helper()
	run := interruptedPost{c: s.c}
	run.start(t)
	select {
	case <-reached:
	case out := <-run.done:
		t.Fatalf("the apply ended before the create was answered:\n%s", out)
	}
	start := time.Now()
	if signal != 0 {
		run.signal(signal)
	}
	s.out = <-run.done
	took := time.Since(start)
	t.Logf("stopped after %s", took)
	if signal != 0 && took > 7*time.Second {
		t.Errorf("the apply took %s to stop. A CI cancel allows 7.5 seconds:\n%s", took, s.out)
	}
}

// The first create is dropped before the platform sees it. The second one
// lands, and the run ends before its answer.
func TestAccCancel_SecondCreateIsReadBack(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it drops the first create and holds the answer to the second")
	for _, kind := range stoppedKinds() {
		for _, how := range []string{"interrupt", "timeout", "timeout-taint"} {
			if how == "timeout-taint" && !strings.HasSuffix(kind.name, "-token") {
				continue // The row is tainted then, as after any create that timed out.
			}
			t.Run(kind.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("two", kind.name, how)
				s := openCreate{kind: kind, beside: projectAPIPath("/networking/networks/" + name + "-beside")}
				s.c, _, s.config = newBesideRun(t, kind, name)
				s.besideUID = fakeUID(t, s.beside)
				reached := make(chan struct{}, 9)
				var posts atomic.Int32
				s.u = &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
					reached <- struct{}{}
					holdRequest(resp.Request)
					return dropAnswer(resp)
				}}
				proxyClusterRequests(t, s.c, s.u.modify, func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, kind.collection) && posts.Add(1) == 1 {
						dropConnection(w)
						return true
					}
					return false
				})
				signal := syscall.SIGINT
				stopped := s.config
				if how != "interrupt" {
					signal = 0
					arguments := "  timeouts { create = \"70s\" }\n"
					if how == "timeout" {
						arguments = "  on_create_timeout = \"keep\"\n" + arguments
					}
					stopped = withArguments(s.config, arguments)
				}
				s.c.write(stopped)
				s.stop(t, reached, signal)
				if got := posts.Load(); got != 2 {
					t.Errorf("the apply sent %d creates, want 2", got)
				}
				s.c.write(s.config)
				if how != "timeout-taint" {
					s.requireRecorded(t)
					return
				}
				// A row would be tainted, and the next apply would replace the
				// object. Without one it finds the object by its token.
				path := requireOneCreate(t, s.u, 0)
				uid := fakeUID(t, path)
				mustSay(t, "apply", s.out, "Apply again with the same create token")
				s.c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
				if got := s.c.heldUID(stoppedAddress(kind)); got != uid {
					t.Errorf("after the next apply the row holds UID %q, want %q", got, uid)
				}
				s.requireDestroyed(t, path)
			})
		}
	}
}

// A second Ctrl-C during the last read of a create that a 504 left open ends
// the apply at once.
func TestAccCancel_SecondInterruptAfterGatewayTimeout(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes a create's answer and holds the reads after it")
	kind := unreadKinds()[0]
	c, _, config := newBesideRun(t, kind, "twice-gateway")
	priorState, err := os.ReadFile(filepath.Join(c.dir, "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(priorState) {
		t.Fatal("the state before the interrupted apply is invalid")
	}
	reading := make(chan struct{}, 9)
	var over atomic.Bool
	u := &unreadCreate{collection: kind.collection, spoil: func(r *http.Response) error {
		return rewriteResponse(r, http.StatusGatewayTimeout, map[string]any{"message": "upstream timed out"})
	}}
	proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
		if _, path, _ := u.seen(); path != "" && !over.Load() && r.Method == http.MethodGet {
			reading <- struct{}{}
			holdRequest(r)
		}
		return false
	})
	c.write(config)
	run := interruptedPost{c: c}
	run.start(t)
	<-reading
	run.signal(syscall.SIGINT)
	select {
	case <-reading:
	case out := <-run.done:
		over.Store(true)
		c.step("destroy", 0, "", "destroy", "-auto-approve")
		t.Fatalf("the apply ended without a last read:\n%s", out)
	}
	run.signal(syscall.SIGINT)
	again := time.Now()
	out := <-run.done
	over.Store(true)
	if took := time.Since(again); took > 2*time.Second {
		t.Errorf("the second interrupt took %s to stop the apply:\n%s", took, out)
	}
	restoreCutState(t, c, priorState)
	uid := fakeUID(t, requireOneCreate(t, u, 0))
	c.step("apply again", 1, `adopt_uid = "`+uid+`"`, "apply", "-auto-approve")
	c.write(withArguments(config, "  adopt_uid = \""+uid+"\"\n"))
	c.step("follow the advice", 0, "0 destroyed", "apply", "-auto-approve")
	c.step("destroy", 0, "", "destroy", "-auto-approve")
}

// restoreCutState restores the state before the interrupted apply if the
// second interrupt cut a write. Terraform can stop before writing its backup.
func restoreCutState(t *testing.T, c *cliRun, priorState []byte) {
	t.Helper()
	at := filepath.Join(c.dir, "terraform.tfstate")
	state, err := os.ReadFile(at)
	if err != nil {
		t.Fatal(err)
	}
	if json.Valid(state) {
		return
	}
	t.Logf("the interrupt cut the state file at %d bytes", len(state))
	backup, err := os.ReadFile(at + ".backup")
	switch {
	case os.IsNotExist(err):
		backup = priorState
	case err != nil:
		t.Fatal(err)
	}
	if !json.Valid(backup) {
		t.Fatal("the state backup is invalid")
	}
	if err := os.WriteFile(at, backup, 0o600); err != nil {
		t.Fatal(err)
	}
}
