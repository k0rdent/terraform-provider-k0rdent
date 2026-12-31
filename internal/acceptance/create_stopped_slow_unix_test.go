//go:build unix

package acceptance

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// The create's answer never comes. The platform answers the read after the
// cancel just in time, and no read after that one. The apply still has to
// save its state before a CI runner sends the second signal.
func TestAccCancel_CreateReadBackThenSilence(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the fake's answers")
	for _, kind := range unreadKinds() {
		if kind.adopts {
			continue // Nothing on the object proves the create, so no row is kept.
		}
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			c, _, config := newBesideRun(t, kind, dashed("late", kind.name))
			address := "k0rdent_" + kindType(kind) + ".it"
			reached := make(chan struct{}, 9)
			var reads atomic.Int32
			var over atomic.Bool
			hold := func(r *http.Request, limit time.Duration) {
				select {
				case <-r.Context().Done():
				case <-time.After(limit):
				}
			}
			u := &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
				reached <- struct{}{}
				hold(resp.Request, 20*time.Second)
				return dropAnswer(resp)
			}}
			proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
				if _, path, _ := u.seen(); path != "" && !over.Load() && r.Method == http.MethodGet {
					if reads.Add(1) == 1 {
						hold(r, 700*time.Millisecond)
					} else {
						hold(r, 20*time.Second)
					}
				}
				return false
			})
			c.write(config)
			run := interruptedPost{c: c}
			run.start(t)
			<-reached
			run.signal(syscall.SIGINT)
			start := time.Now()
			out := <-run.done
			took := time.Since(start)
			over.Store(true)
			t.Logf("stopped after %s with %d reads", took, reads.Load())
			if took > 7*time.Second {
				t.Errorf("the apply took %s to stop. A CI cancel allows 7.5 seconds:\n%s", took, out)
			}
			uid := fakeUID(t, requireOneCreate(t, u, 0))
			if got := c.heldUID(address); got != uid {
				t.Errorf("the row holds UID %q, want %q:\n%s", got, uid, out)
			}
			// The row was saved from one read of an object that was still being
			// made, so the next apply has to finish it and not replace it.
			c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			if got := c.heldUID(address); got != uid {
				t.Errorf("after the next apply the row holds UID %q, want %q", got, uid)
			}
			c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

// The object that the stopped create left fails afterwards. Its row was read
// back while the platform still made it, and the next plan may not take it for
// finished.
func TestAccCancel_CreateReadBackThenFailed(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the fake's answer and makes the create fail")
	for _, kind := range unreadKinds() {
		marker := map[string]string{"cluster": "fake-create-fails", "file-store": "fake-settles-failed"}[kind.name]
		if marker == "" {
			continue
		}
		for _, next := range []string{"apply", "destroy", "destroy without a refresh"} {
			t.Run(kind.name+"/"+next, func(t *testing.T) {
				t.Parallel()
				name := dashed("broken", kind.name, strings.ReplaceAll(next, " ", "-"))
				c, before, _ := newBesideRun(t, kind, name)
				reached := make(chan struct{}, 9)
				u := &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
					reached <- struct{}{}
					<-resp.Request.Context().Done()
					return dropAnswer(resp)
				}}
				proxyClusterRequests(t, c, u.modify, nil)
				object := strings.ReplaceAll(kind.config, `display_name = "NAME"`, `display_name = "NAME `+marker+`"`)
				c.write(before + strings.ReplaceAll(object, "NAME", name))
				run := interruptedPost{c: c}
				run.start(t)
				<-reached
				run.signal(syscall.SIGINT)
				out := <-run.done
				path := requireOneCreate(t, u, 0)
				if got, want := c.heldUID("k0rdent_"+kindType(kind)+".it"), fakeUID(t, path); got != want {
					t.Errorf("the row holds UID %q, want %q:\n%s", got, want, out)
				}
				waitForRowState(t, path, "failed")
				switch next {
				case "apply":
					c.step("plan", 2, "failed", "plan", "-detailed-exitcode")
				case "destroy without a refresh":
					c.step(next, 0, "", "destroy", "-auto-approve", "-refresh=false")
				}
				c.step("destroy", 0, "", "destroy", "-auto-approve")
				if status, _, err := readFake(path); err != nil || status != http.StatusNotFound {
					t.Errorf("after the destroy %s answers %d %v, want 404", path, status, err)
				}
			})
		}
	}
}

// A second Ctrl-C during the read after the first one ends the apply at once.
func TestAccCancel_SecondInterruptDuringTheReadBack(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it drops the create's answer and holds the read after it")
	kind := unreadKinds()[0]
	c, _, config := newBesideRun(t, kind, "twice-read-back")
	reading := make(chan struct{}, 9)
	u := &unreadCreate{collection: kind.collection, spoil: dropAnswer}
	var over atomic.Bool
	proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
		if _, path, _ := u.seen(); path != "" && !over.Load() && r.Method == http.MethodGet {
			reading <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
		}
		return false
	})
	c.write(config)
	run := interruptedPost{c: c}
	run.start(t)
	<-reading
	state := filepath.Join(c.dir, "terraform.tfstate")
	before, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	run.signal(syscall.SIGINT)
	first := time.Now()
	<-reading // The read with the limit of its own.
	t.Logf("the read after the first interrupt started after %s", time.Since(first))
	// The CLI saves its state in place after the first interrupt. A second one
	// during that write leaves an empty file.
	if !testwait.Within(t.Context(), 10*time.Second, 5*time.Millisecond, func(context.Context) bool {
		after, err := os.Stat(state)
		raw, readErr := os.ReadFile(state)
		return err == nil && readErr == nil && after.ModTime().After(before.ModTime()) && json.Valid(raw)
	}) {
		t.Error("the CLI didn't save its state after the first interrupt")
	}
	run.signal(syscall.SIGINT)
	again := time.Now()
	out := <-run.done
	over.Store(true)
	took := time.Since(again)
	t.Logf("stopped after %s", took)
	if took > 2*time.Second {
		t.Errorf("the second interrupt took %s to stop the apply:\n%s", took, out)
	}
	// Terraform left before it could save a row, so the next apply names the
	// object and asks for it.
	uid := fakeUID(t, requireOneCreate(t, u, 0))
	c.step("apply again", 1, `adopt_uid = "`+uid+`"`, "apply", "-auto-approve")
	c.write(strings.Replace(config, "  id           = \"twice-read-back\"\n", "  id = \"twice-read-back\"\n  adopt_uid = \""+uid+"\"\n", 1))
	c.step("follow the advice", 0, "0 destroyed", "apply", "-auto-approve")
	if got := c.heldUID("k0rdent_network.it"); got != uid {
		t.Errorf("the row holds UID %q, want %q", got, uid)
	}
	c.step("destroy", 0, "", "destroy", "-auto-approve")
}
