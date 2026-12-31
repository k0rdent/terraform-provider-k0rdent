//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The pipeline is cancelled while a create's answer is lost. The provider
// reads the object back once, records it, and the next apply makes no second
// one.
func TestAccCancel_CreateIsReadBack(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds a create's answer in front of the fake")
	for _, kind := range unreadKinds() {
		// The cancel comes while the answer is still out, or during the first
		// read after the connection was dropped.
		for _, when := range []string{"answer", "read"} {
			t.Run(kind.name+"/"+when, func(t *testing.T) {
				t.Parallel()
				name := dashed("stop", kind.name, when)
				c, _, config := newBesideRun(t, kind, name)
				beside := projectAPIPath("/networking/networks/" + name + "-beside")
				besideUID := fakeUID(t, beside)
				reached := make(chan struct{}, 9)
				var held atomic.Bool
				hold := func(r *http.Request) {
					reached <- struct{}{}
					select {
					case <-r.Context().Done():
					case <-time.After(20 * time.Second):
					}
				}
				u := &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
					if when == "answer" {
						hold(resp.Request)
					}
					return dropAnswer(resp)
				}}
				proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
					if when == "read" && r.Method == http.MethodGet {
						if _, path, _ := u.seen(); path != "" && r.URL.Path == path && held.CompareAndSwap(false, true) {
							hold(r)
						}
					}
					return false
				})
				c.write(config)
				run := interruptedPost{c: c}
				run.start(t)
				select {
				case <-reached:
				case out := <-run.done:
					t.Fatalf("the apply ended before the create was answered:\n%s", out)
				}
				run.signal(syscall.SIGINT)
				if !run.stopsWithin(cancelLimit) {
					t.Errorf("the apply still ran %s after it was cancelled", cancelLimit)
				}
				out := <-run.done
				uid := fakeUID(t, requireOneCreate(t, u, 0))
				if kind.adopts {
					mustSay(t, "apply", out, "adopt_uid", uid)
					c.write(strings.Replace(config, "  id = \""+name+"\"\n", "  id = \""+name+"\"\n  adopt_uid = \""+uid+"\"\n", 1))
				} else if got := c.heldUID("k0rdent_" + kindType(kind) + ".it"); got != uid {
					t.Errorf("the row holds UID %q, want %q:\n%s", got, uid, out)
				}
				c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
				requireOneCreate(t, u, 0)
				if got := c.heldUID("k0rdent_" + kindType(kind) + ".it"); got != uid {
					t.Errorf("after the next apply the row holds UID %q, want %q", got, uid)
				}
				if got := fakeUID(t, beside); got != besideUID {
					t.Errorf("the network beside it was replaced")
				}
				c.step("destroy", 0, "", "destroy", "-auto-approve")
			})
		}
	}
}

// The platform stays silent after the create, for the reads as well. The apply
// still stops before a CI runner kills it, records nothing and says how to
// check. The configuration with the `adopt_uid` line it asks for then works.
func TestAccCancel_CreateWithoutAnyAnswer(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the fake's answers")
	for _, kind := range unreadKinds() {
		if kind.name != "cluster" && kind.name != "network" {
			continue
		}
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("silent", kind.name)
			c, _, config := newBesideRun(t, kind, name)
			reached := make(chan struct{}, 9)
			var over atomic.Bool
			silent := func(r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(20 * time.Second):
				}
			}
			u := &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
				reached <- struct{}{}
				silent(resp.Request)
				return dropAnswer(resp)
			}}
			proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
				if _, path, _ := u.seen(); path != "" && !over.Load() && r.Method == http.MethodGet {
					silent(r)
				}
				return false
			})
			c.write(config)
			run := interruptedPost{c: c}
			run.start(t)
			<-reached
			run.signal(syscall.SIGINT)
			if !run.stopsWithin(7 * time.Second) {
				t.Error("the apply takes more than 7 seconds to stop. A CI cancel allows 7.5 seconds")
			}
			out := <-run.done
			over.Store(true)
			mustSay(t, "cancelled apply", out, "Could not confirm the "+kind.name+" was created", "Nothing is recorded in state", "adopt_uid")
			uid := fakeUID(t, requireOneCreate(t, u, 0))
			c.write(strings.Replace(config, "  id = \""+name+"\"\n", "  id = \""+name+"\"\n  adopt_uid = \""+uid+"\"\n", 1))
			if kind.name == "network" {
				c.write(strings.Replace(config, "  id           = \""+name+"\"\n", "  id = \""+name+"\"\n  adopt_uid = \""+uid+"\"\n", 1))
			}
			c.step("follow the advice", 0, "0 destroyed", "apply", "-auto-approve")
			if got := c.heldUID("k0rdent_" + kindType(kind) + ".it"); got != uid {
				t.Errorf("the row holds UID %q, want %q", got, uid)
			}
			c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}
