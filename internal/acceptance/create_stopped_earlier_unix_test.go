//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// An earlier run's create reaches the platform while this run sends its own.
// Cancellation comes before this run reads the object. The object has the same
// create token and a different immutable setting. Recording it in state would
// make the next plan replace an object that this run didn't create.
func TestAccCancel_EarlierCreateWithOtherSettingsIsNotRecorded(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hides an object until a create was refused for it")
	changes := map[string][2]string{
		"network-token":    {"mtu = 9000", "mtu = 1500"},
		"subnet-token":     {"prefix_length = 28", "prefix_length = 27"},
		"file-store-token": {`share_type   = "general"`, `share_type   = "high-speed"`},
		"cluster-token":    {`display_name = "`, "ssh_access = [{ username = \"other\", ssh_public_keys = [\"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\"] }]\n  display_name = \""},
	}
	for _, kind := range stoppedKinds() {
		change, ok := changes[kind.name]
		if !ok {
			continue
		}
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("earlier", kind.name)
			earlier, before, config := newBesideRun(t, kind, name)
			u := &unreadCreate{collection: kind.collection, spoil: func(*http.Response) error { return nil }}
			proxyClusterRequests(t, earlier, u.modify, nil)
			earlier.write(config)
			earlier.must("apply", "-auto-approve")
			object := requireOneCreate(t, u, 0)
			uid := fakeUID(t, object)

			c := newCLIRun(t)
			var refused, held atomic.Bool
			reached := make(chan struct{}, 9)
			proxyClusterRequests(t, c, func(r *http.Response) error {
				if r.Request.Method == http.MethodPost && strings.HasSuffix(r.Request.URL.Path, kind.collection) {
					if r.StatusCode != http.StatusConflict {
						t.Errorf("the create answers %d, want 409", r.StatusCode)
					}
					refused.Store(true)
				}
				return nil
			}, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || r.URL.Path != object {
					return false
				}
				if !refused.Load() {
					status, body, err := readFake(object + "-absent")
					if err != nil {
						status = http.StatusInternalServerError
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, err = w.Write(body)
					return err == nil
				}
				if held.CompareAndSwap(false, true) {
					reached <- struct{}{}
					holdRequest(r)
				}
				return false
			})
			same := strings.Replace(strings.TrimPrefix(config, before), "k0rdent_network.parent.id", `"`+name+`-net"`, 1)
			other := strings.Replace(same, change[0], change[1], 1)
			if other == same {
				t.Fatalf("%q isn't in the configuration", change[0])
			}
			c.write(withArguments(other, "  allow_replace = true\n"))
			s := openCreate{c: c}
			s.stop(t, reached, syscall.SIGINT)
			if got := strings.TrimSpace(c.must("state", "list")); got != "" {
				out, _ := c.runCode("plan", "-no-color")
				t.Errorf("the stopped apply recorded %s:\n%s\nand the next plan:\n%s", got, s.out, out)
			}
			c.step("apply again", 1, "", "apply", "-auto-approve")
			if got := fakeUID(t, object); got != uid {
				t.Errorf("the next apply replaced %s with %s", uid, got)
			}
			// With the settings that the object has, the next apply takes it over.
			c.write(same)
			c.step("apply with its settings", 0, "0 destroyed", "apply", "-auto-approve")
			if got := c.heldUID(stoppedAddress(kind)); got != uid {
				t.Errorf("the row holds UID %q, want %q", got, uid)
			}
			earlier.step("plan of the earlier run", 0, "No changes", "plan", "-detailed-exitcode")
			earlier.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

// The platform answers the read after the cancel just in time, and the one that
// compares the settings never. Both share one second, so the apply still saves
// its state before a CI runner sends the second signal. The object has no row
// then, and the next apply finds it by its token.
func TestAccCancel_TokenCreateReadBackThenSilence(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the fake's answers")
	for _, kind := range stoppedKinds() {
		if !strings.HasSuffix(kind.name, "-token") {
			continue
		}
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			s := openCreate{kind: kind}
			s.c, _, s.config = newBesideRun(t, kind, dashed("silent", kind.name))
			reached := make(chan struct{}, 9)
			var reads atomic.Int32
			var over atomic.Bool
			s.u = &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
				reached <- struct{}{}
				holdRequest(resp.Request)
				return dropAnswer(resp)
			}}
			proxyClusterRequests(t, s.c, s.u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
				if _, path, _ := s.u.seen(); path == "" || over.Load() || r.Method != http.MethodGet {
					return false
				}
				if reads.Add(1) == 1 {
					select {
					case <-r.Context().Done():
					case <-time.After(700 * time.Millisecond):
					}
				} else {
					holdRequest(r)
				}
				return false
			})
			s.c.write(s.config)
			s.stop(t, reached, syscall.SIGINT)
			over.Store(true)
			if reads.Load() < 2 {
				t.Errorf("%d reads after the create, want the comparison too", reads.Load())
			}
			uid := fakeUID(t, requireOneCreate(t, s.u, 0))
			s.c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
			s.c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			if got := s.c.heldUID(stoppedAddress(kind)); got != uid {
				t.Errorf("the row holds UID %q, want %q", got, uid)
			}
			s.c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

// A replacement with `create_before_destroy` is cancelled while the create of
// the new object is open. The old object stays until an apply finishes the
// replacement, and the new one isn't made twice.
func TestAccCancel_CreateBeforeDestroyLeftOpen(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes a create's answer and holds the read after it")
	for _, token := range []bool{false, true} {
		name := map[bool]string{false: "swap-plain", true: "swap-token"}[token]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := func(suffix, mtu string) string {
				proof := `id = "` + name + suffix + `"`
				if token {
					proof += "\n  create_token = \"swap-create-token" + suffix + `"`
				}
				return `
resource "k0rdent_network" "it" {
  ` + proof + `
  display_name  = "swap"
  allow_replace = true
  evpn          = { service_type = "l3vpn", mtu = ` + mtu + ` }
  lifecycle { create_before_destroy = true }
}`
			}
			const address = "k0rdent_network.it"
			c := newCLIRun(t)
			c.addEnv(provider.EnvVar("POLL_INTERVAL"), "50ms")
			c.write(config("-a", "9000"))
			c.must("apply", "-auto-approve")
			oldUID := c.heldUID(address)
			oldPath := projectAPIPath("/networking/networks/" + name + "-a")

			reached := make(chan struct{}, 9)
			var held atomic.Bool
			u := &unreadCreate{collection: "/networking/networks", spoil: func(r *http.Response) error {
				return rewriteResponse(r, http.StatusGatewayTimeout, map[string]any{"message": "upstream timed out"})
			}}
			proxyClusterRequests(t, c, u.modify, func(_ http.ResponseWriter, r *http.Request) bool {
				if _, path, _ := u.seen(); path != "" && r.Method == http.MethodGet && r.URL.Path == path && held.CompareAndSwap(false, true) {
					reached <- struct{}{}
					holdRequest(r)
				}
				return false
			})
			c.write(config("-b", "1500"))
			s := openCreate{c: c}
			s.stop(t, reached, syscall.SIGINT)
			if got := fakeUID(t, oldPath); got != oldUID {
				t.Errorf("the stopped apply left the old network with UID %q, want %q", got, oldUID)
			}
			uid := fakeUID(t, requireOneCreate(t, u, 0))
			out, code := c.runCode("apply", "-auto-approve", "-no-color")
			if got := c.heldUID(address); code != 0 || got != uid {
				t.Errorf("the next apply exits %d and the row holds UID %q, want %q:\n%s", code, got, uid, out)
			}
			if status, _, err := readFake(oldPath); err != nil || status != http.StatusNotFound {
				t.Errorf("the old network answers %d %v, want 404", status, err)
			}
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}
