//go:build unix

package acceptance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	earlierToken = "token-last-earlier"
	laterToken   = "token-last-later"
)

// clusterChange is one cluster's settings before or after a change.
type clusterChange struct {
	version, workers, storage int
	grouped                   bool
	display, token            string
}

func (s clusterChange) config(name string) string {
	groups := "[]"
	if s.grouped {
		groups = onlyGroupA()
	}
	return formatted(fmt.Sprintf(`
resource %q "a" {
  id = "%s-sg"
}

resource %q "test" {
  id                  = %q
  cluster_type        = %q
  display_name        = %q
  storage_ceiling_gib = %d
  security_groups     = %s
%s  node_pool = {
    "workers" = { node_count = %d }
  }
}
`, securityGroupType, name, clusterType, name, inferenceVersion(s.version), s.display, s.storage, groups, tokenLine(s.token), s.workers))
}

func beforeTokenChange() clusterChange {
	return clusterChange{version: 1, workers: 2, storage: 100, display: "before", token: earlierToken}
}

// writeKiller kills a run at a chosen write to one cluster, once the platform
// has accepted it and before the provider hears of it.
type writeKiller struct {
	c       *cliRun
	killAt  atomic.Int32
	sent    chan struct{}
	release chan struct{}
	writes  []string // What each write sent, in order.
}

func newWriteKiller(t *testing.T, name string) *writeKiller {
	t.Helper()
	k := &writeKiller{c: newCLIRun(t), sent: make(chan struct{}, 1), release: make(chan struct{})}
	path := clusterAPIPath(name)
	proxyClusterRequests(t, k.c, func(resp *http.Response) error {
		req := resp.Request
		if req.Method == http.MethodGet || !strings.HasPrefix(req.URL.Path, path) || k.killAt.Load() == 0 {
			return nil
		}
		if k.killAt.Add(-1) == 0 {
			k.sent <- struct{}{}
			<-k.release
		}
		return nil
	}, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodGet || !strings.HasPrefix(req.URL.Path, path) || k.killAt.Load() == 0 {
			return false
		}
		body, err := io.ReadAll(req.Body)
		var fields map[string]any
		if err = errors.Join(err, json.Unmarshal(body, &fields)); err != nil {
			t.Error(err)
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		k.writes = append(k.writes, strings.Join(slices.Sorted(maps.Keys(fields)), "+"))
		return false
	})
	return k
}

// kill applies config and kills the run at its nth write.
func (k *writeKiller) kill(t *testing.T, config string, n int32) {
	t.Helper()
	k.c.write(config)
	k.killAt.Store(n)
	p := interruptedPost{c: k.c}
	p.start(t)
	defer close(k.release)
	select {
	case <-k.sent:
		p.kill(t)
		k.c.outlivesTheKill(clusterAddr)
	case out := <-p.done:
		t.Fatalf("the apply ended before write %d:\n%s", n, out)
	case <-time.After(2 * time.Minute):
		t.Fatalf("write %d was never sent", n)
	}
}

// killedAtToken kills the run at its final write and returns the CLI fixture.
// The cluster has the new token, but state still has the previous one.
func killedAtToken(t *testing.T, name string, after clusterChange) *cliRun {
	t.Helper()
	k := newWriteKiller(t, name)
	k.c.write(beforeTokenChange().config(name))
	k.c.must("apply", "-auto-approve")
	k.kill(t, after.config(name), 1)
	requireToken(t, name, laterToken)
	return k.c
}

func requireToken(t *testing.T, name, want string) {
	t.Helper()
	if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; got != want {
		t.Errorf("the cluster holds token %q, want %q", got, want)
	}
}

func (c *cliRun) finishes(name, uid string) {
	c.t.Helper()
	c.step("plan without a refresh", 0, "No changes", "plan", "-detailed-exitcode", "-refresh=false")
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	if got := fakeUID(c.t, clusterAPIPath(name)); got != uid {
		c.t.Errorf("the cluster went from uid %s to %s", uid, got)
	}
	requireToken(c.t, name, laterToken)
	c.destroysCleanly(name)
}

func (c *cliRun) destroysCleanly(name string) {
	c.t.Helper()
	c.step("destroy", 0, "", "destroy", "-auto-approve")
	awaitFakeGone(c.t, clusterAPIPath(name))
}

// TestAccCreateToken_KilledAtEveryWrite kills the run at each write in turn.
// The token write comes last, so earlier interruptions leave the recorded token
// consistent with the cluster. After each interruption, the test checks
// recovery and immediate destruction separately.
func TestAccCreateToken_KilledAtEveryWrite(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills the run at each write the fake accepts")
	for _, tc := range []struct {
		name   string
		change func(*clusterChange)
		writes int32
	}{
		{"token", func(*clusterChange) {}, 1},
		{"name", func(s *clusterChange) { s.display = "after" }, 2},
		{"upgrade", func(s *clusterChange) { s.version = 4 }, 3},
		{"scale", func(s *clusterChange) { s.workers = 3 }, 2},
		{"storage", func(s *clusterChange) { s.storage = 200 }, 2},
		{"groups", func(s *clusterChange) { s.grouped = true }, 2},
		{"all", func(s *clusterChange) {
			*s = clusterChange{version: 4, workers: 3, storage: 200, grouped: true, display: "after"}
		}, 7},
	} {
		after := beforeTokenChange()
		tc.change(&after)
		after.token = laterToken
		for at := int32(1); at <= tc.writes; at++ {
			for _, then := range []string{"apply", "saved", "destroy"} {
				t.Run(fmt.Sprintf("%s/%d/%s", tc.name, at, then), func(t *testing.T) {
					t.Parallel()
					name := fmt.Sprintf("last-%s-%d-%s", tc.name, at, then)
					k := newWriteKiller(t, name)
					c := k.c
					c.write(beforeTokenChange().config(name))
					c.must("apply", "-auto-approve")
					uid := fakeUID(t, clusterAPIPath(name))
					k.kill(t, after.config(name), at)
					if at == tc.writes {
						requireToken(t, name, laterToken)
					} else {
						requireToken(t, name, earlierToken)
					}
					switch then {
					case "apply":
						c.step("apply again", 0, "", "apply", "-auto-approve")
					case "saved":
						saved := filepath.Join(c.dir, "saved")
						c.must("plan", "-out="+saved)
						c.step("apply the saved plan", 0, "", "apply", saved)
					case "destroy":
						c.destroysCleanly(name)
						return
					}
					c.finishes(name, uid)
				})
			}
		}
	}
}

// TestAccCreateToken_IsWrittenLast checks that an uninterrupted apply writes
// the token in a separate request after all other changes.
func TestAccCreateToken_IsWrittenLast(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it records the writes the fake accepts")
	const name = "last-order"
	k := newWriteKiller(t, name)
	c := k.c
	c.write(beforeTokenChange().config(name))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, clusterAPIPath(name))
	c.write(clusterChange{version: 4, workers: 3, storage: 200, grouped: true, display: "after", token: laterToken}.config(name))
	k.killAt.Store(99)
	c.must("apply", "-auto-approve")
	k.killAt.Store(0)
	want := []string{"displayName", "securityGroups", "storage", "nodePools", "clusterTypeVersionId", "clusterTypeVersionId", "tags"}
	if !slices.Equal(k.writes, want) {
		t.Errorf("the writes went out as %q, want %q", k.writes, want)
	}
	c.finishes(name, uid)
}

// dropPrivateData leaves the cluster's row without its private data, as a
// second interrupt or a failed replacement does.
func dropPrivateData(t *testing.T, c *cliRun) {
	t.Helper()
	var state map[string]any
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil {
		t.Fatal(err)
	}
	list := func(v any) []any {
		items, ok := v.([]any)
		if !ok {
			t.Fatalf("state holds %T, want a list", v)
		}
		return items
	}
	object := func(v any) map[string]any {
		fields, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("state holds %T, want an object", v)
		}
		return fields
	}
	dropped := 0
	for _, r := range list(state["resources"]) {
		if row := object(r); row["type"] == clusterType {
			for _, i := range list(row["instances"]) {
				delete(object(i), "private")
				dropped++
			}
		}
	}
	serial, ok := state["serial"].(float64)
	if !ok || dropped != 1 {
		t.Fatalf("dropped the private data of %d clusters in serial %v, want 1", dropped, state["serial"])
	}
	state["serial"] = serial + 1
	writeFile(t, filepath.Join(c.dir, "dropped.tfstate"), string(mustJSON(t, state)))
	c.must("state", "push", "dropped.tfstate")
}

// TestAccCreateToken_KilledTokenWriteRecovers simulates a token write accepted
// before Terraform could save it. Reapplying the configuration recovers the
// cluster unless its row remains tainted, in which case Terraform replaces it.
func TestAccCreateToken_KilledTokenWriteRecovers(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills the run at the token write and edits the cluster behind it")
	after := beforeTokenChange()
	after.token = laterToken
	for name, then := range map[string]func(t *testing.T, c *cliRun, name string){
		// Something else upgrades the cluster before the next apply. The refresh
		// finds the token, so that apply has nothing to write and leaves the version.
		"upgraded": func(t *testing.T, c *cliRun, name string) {
			path := clusterAPIPath(name)
			mustSend(t, http.MethodPost, path+"/upgrade", `{}`)
			untilState(t, path, "active")
			unchanged := clusterWrites(t, path)
			c.step("apply over a newer version", 0, "Cluster version advanced outside Terraform", "apply", "-auto-approve")
			unchanged("the apply over a newer version")
		},
		"private data lost": func(t *testing.T, c *cliRun, _ string) { dropPrivateData(t, c) },
		"private data lost, no refresh": func(t *testing.T, c *cliRun, _ string) {
			dropPrivateData(t, c)
			c.step("apply without a refresh", 0, "", "apply", "-auto-approve", "-refresh=false")
		},
		"tainted, then untainted": func(t *testing.T, c *cliRun, name string) {
			c.must("taint", clusterType+".test")
			unchanged := clusterWrites(t, clusterAPIPath(name))
			c.step("plan the replacement", 2, taintedReplaced(t), "plan", "-detailed-exitcode")
			c.must("untaint", clusterType+".test")
			unchanged("the plan")
		},
		"adopt only": func(t *testing.T, c *cliRun, name string) {
			adopting := strings.Replace(after.config(name), "  node_pool", "  adopt_only = true\n  on_create_timeout = \"keep\"\n  node_pool", 1)
			c.write(formatted(adopting))
			c.step("apply with adopt_only", 0, "", "apply", "-auto-approve")
			dropPrivateData(t, c) // The row alone has to hold the new token too.
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id := "last-then-" + strings.NewReplacer(" ", "-", ",", "").Replace(name)
			c := killedAtToken(t, id, after)
			uid := fakeUID(t, clusterAPIPath(id))
			then(t, c, id)
			c.step("apply again", 0, "", "apply", "-auto-approve")
			c.finishes(id, uid)
		})
	}
}

// TestAccCreateToken_KilledTokenWriteStaysOwned drops private data after an
// interrupted token write. The row's UID still identifies the cluster, so apply
// can restore the configured token and destroy can delete the cluster. Neither
// operation may modify a different cluster with the same name.
func TestAccCreateToken_KilledTokenWriteStaysOwned(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills the run at the token write and edits tags behind it")
	after := beforeTokenChange()
	after.token = laterToken
	for _, lost := range []bool{false, true} {
		killed := func(t *testing.T, name string) *cliRun {
			t.Helper()
			c := killedAtToken(t, name, after)
			if lost {
				dropPrivateData(t, c)
			}
			return c
		}
		for _, tc := range []struct{ name, token, config string }{
			{"another token", "another-deployment", laterToken},
			{"no token", "", laterToken},
			{"a third token configured", laterToken, "token-last-third"},
		} {
			for _, then := range []string{"apply", "destroy"} {
				t.Run(fmt.Sprintf("%s/lost=%t/%s", tc.name, lost, then), func(t *testing.T) {
					t.Parallel()
					name := dashed("last-own", tc.name, fmt.Sprint(lost), then)
					c := killed(t, name)
					retokened(t, c, name, tc.token, tc.config, then)
				})
			}
		}
		// The token is the proof, so another state can take the cluster over. It
		// writes nothing for that, and the first row still has the UID.
		t.Run(fmt.Sprintf("a claim since the kill/lost=%t", lost), func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("last-own-claimed-%t", lost)
			path := clusterAPIPath(name)
			c := killed(t, name)
			uid := fakeUID(t, path)
			unchanged := clusterWrites(t, path)
			other := newCLIRun(t)
			other.write(strings.ReplaceAll(after.config(name), name+"-sg", name+"-other-sg"))
			other.step("take the cluster over", 0, "its create token matches", "apply", "-auto-approve")
			c.step("apply", 0, "", "apply", "-auto-approve")
			unchanged("the takeover and the apply")
			for _, run := range []*cliRun{c, other} {
				if got := run.heldUID(clusterType + ".test"); got != uid {
					t.Errorf("a state holds uid %q, want %q", got, uid)
				}
			}
			c.deletesOnce(path)
			other.must("destroy", "-auto-approve")
		})
		for _, token := range []string{laterToken, "another-deployment"} {
			t.Run(fmt.Sprintf("a reused name/lost=%t/%s", lost, token), func(t *testing.T) {
				t.Parallel()
				name := dashed("last-own-reused", fmt.Sprint(lost), token)
				reusedAfterKill(t, killed(t, name), name, token)
			})
		}
	}
}

// retokened gives a killed run's cluster another token, or none, and then acts
// on it with the configured one.
func retokened(t *testing.T, c *cliRun, name, token, configured, then string) {
	t.Helper()
	path := clusterAPIPath(name)
	uid, tags := fakeUID(t, path), map[string]string{}
	if token != "" {
		tags[createTokenKey] = token
	}
	mustSend(t, http.MethodPatch, path, string(mustJSON(t, map[string]any{"tags": tags})))
	setting := beforeTokenChange()
	setting.token = configured
	c.write(setting.config(name))
	if then == "destroy" {
		c.deletesOnce(path)
		return
	}
	writes := clusterWrites(t, path, 1)
	c.step("apply", 0, tokenRewritten, "apply", "-auto-approve")
	writes("the apply")
	tags[createTokenKey] = configured
	if row := rowOf(t, path); row.State != "active" || fakeUID(t, path) != uid || !maps.Equal(fakeTags(t, path), tags) {
		t.Errorf("the cluster reads %s with %v, want active with %v", row.State, fakeTags(t, path), tags)
	}
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	c.deletesOnce(path)
}

// reusedAfterKill simulates another deployment reusing the deleted cluster's
// name after a run stops. The old row can't authorize writes to that cluster.
// After refresh, a new create can adopt it only if the token matches exactly.
func reusedAfterKill(t *testing.T, c *cliRun, name, token string) {
	t.Helper()
	path := clusterAPIPath(name)
	first := fakeUID(t, path)
	other := madeElsewhere(t, name, token)
	uid := fakeUID(t, path)
	c.onlyDropsTheRow(clusterAddr, path, first)
	c.leaves(path, 1, "Nothing was written", "apply", "-auto-approve", "-refresh=false")
	if token != laterToken {
		c.leaves(path, 1, setBackToken, "apply", "-auto-approve")
		c.leaves(path, 0, "", "destroy", "-auto-approve")
		requireNoManagedState(t, c)
		other.must("destroy", "-auto-approve")
		return
	}
	c.leaves(path, 0, "its create token matches", "apply", "-auto-approve")
	if got := c.heldUID(clusterType + ".test"); got != uid {
		t.Errorf("the takeover holds uid %q, want %q", got, uid)
	}
	c.finishes(name, uid)
	other.must("destroy", "-auto-approve")
}

// TestAccCreateToken_KilledTokenWriteTaintedIsReplaced checks that a normal
// apply after tainting the interrupted run's row deletes the original cluster
// once and creates one replacement.
func TestAccCreateToken_KilledTokenWriteTaintedIsReplaced(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills the run at the token write")
	const name = "last-tainted-replaced"
	path := clusterAPIPath(name)
	after := beforeTokenChange()
	after.token = laterToken
	c := killedAtToken(t, name, after)
	uid := fakeUID(t, path)
	c.must("taint", clusterType+".test")
	deletes := countRequests(t, http.MethodDelete, path)
	c.step("replace the tainted cluster", 0, "1 added, 0 changed, 1 destroyed", "apply", "-auto-approve")
	deletes(1)
	next := fakeUID(t, path)
	if got := c.heldUID(clusterType + ".test"); next == uid || got != next {
		t.Errorf("the platform has uid %s and state %s after uid %s was replaced", next, got, uid)
	}
	c.finishes(name, next)
}

// TestAccCreateToken_BackupState restores a backup that predates two token
// changes but contains the cluster's UID. The plan shows the token change and
// apply restores the older token. Destroy can still delete the cluster.
func TestAccCreateToken_BackupState(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it restores an older state file")
	for _, then := range []string{"apply", "destroy"} {
		t.Run(then, func(t *testing.T) {
			t.Parallel()
			actsFromBackup(t, "last-backup-"+then, then)
		})
	}
}

func actsFromBackup(t *testing.T, name, then string) {
	t.Helper()
	c := newCLIRun(t)
	state := filepath.Join(c.dir, "terraform.tfstate")
	setting := beforeTokenChange()
	c.write(setting.config(name))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, clusterAPIPath(name))
	backup, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"token-last-middle", laterToken} {
		setting.token = token
		c.write(setting.config(name))
		c.must("apply", "-auto-approve")
	}
	if err := os.WriteFile(state, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	path := clusterAPIPath(name)
	setting.token, setting.display = "token-last-middle", "stale"
	c.write(setting.config(name))
	if then == "destroy" {
		c.deletesOnce(path)
		return
	}
	unchanged := clusterWrites(t, path)
	c.step("plan the middle token", 2, tokenRewritten, "plan", "-detailed-exitcode")
	unchanged("the plan")
	writes := clusterWrites(t, path, 2)
	c.step("apply the middle token", 0, tokenRewritten, "apply", "-auto-approve")
	writes("the apply")
	requireToken(t, name, "token-last-middle")
	setting.token, setting.display = laterToken, "before"
	c.write(setting.config(name))
	c.step("apply the live token", 0, tokenRewritten, "apply", "-auto-approve")
	c.finishes(name, uid)
}

// signalledTwice is a cluster whose run got sig twice while its group change
// was running, and whether Terraform kept the cluster's row.
func signalledTwice(t *testing.T, name string, sig syscall.Signal) (*cliRun, bool) {
	t.Helper()
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	var armed, hanging atomic.Bool
	hung, release := make(chan struct{}, 1), make(chan struct{})
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		req := resp.Request
		if armed.Load() && req.Method == http.MethodPatch && resp.StatusCode == http.StatusAccepted && req.URL.Path == path {
			hanging.Store(true)
			hung <- struct{}{}
		}
		if hanging.Load() {
			<-release
		}
		return nil
	}, nil)
	c.write(beforeTokenChange().config(name))
	c.must("apply", "-auto-approve")
	after := beforeTokenChange()
	after.grouped, after.token = true, laterToken
	c.write(after.config(name))
	armed.Store(true)
	p := interruptedPost{c: c}
	p.start(t)
	<-hung
	p.signal(sig)
	if p.stopsWithin(500 * time.Millisecond) {
		t.Error("the first signal already ended the run")
	}
	p.signal(sig)
	<-p.done
	armed.Store(false)
	hanging.Store(false)
	close(release)
	untilState(t, path, "active")
	requireToken(t, name, earlierToken)
	return c, strings.Contains(c.must("state", "pull"), clusterType)
}

// TestAccCreateToken_TwoSignalsDuringAGroupChange stops Terraform before the
// provider returns. A saved row can lack private data. The group change is
// still running, so the provider hasn't sent the token and the old token still
// matches state.
func TestAccCreateToken_TwoSignalsDuringAGroupChange(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the reads after a group change")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, then := range []string{"apply", "destroy"} {
			t.Run(fmt.Sprintf("%d/%s", int(sig), then), func(t *testing.T) {
				t.Parallel()
				for try := range 8 {
					name := fmt.Sprintf("last-signals-%d-%s-%d", int(sig), then, try)
					path := clusterAPIPath(name)
					c, kept := signalledTwice(t, name, sig)
					if !kept {
						// Terraform itself can leave an empty state file here, with nothing to recover.
						mustSend(t, http.MethodDelete, path, "")
						awaitFakeGone(t, path)
						group := projectAPIPath("/networking/security-groups/" + name + "-sg")
						mustSend(t, http.MethodDelete, group, "")
						awaitFakeGone(t, group)
						continue
					}
					if then == "destroy" {
						c.destroysCleanly(name)
						return
					}
					uid := fakeUID(t, path)
					c.step("apply again", 0, "", "apply", "-auto-approve")
					c.finishes(name, uid)
					return
				}
				t.Fatal("no run left a row to recover")
			})
		}
	}
}

// TestAccCreateToken_ScopedKindsWriteNoNewToken checks that networks and
// security groups write the token only at creation. Changing the configured
// token during an update sends no token write, even if the run is interrupted.
func TestAccCreateToken_ScopedKindsWriteNoNewToken(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills the run at an update the fake accepts")
	for _, kind := range []string{"network", "group"} {
		for _, then := range []string{"apply", "destroy"} {
			t.Run(kind+"/"+then, func(t *testing.T) {
				t.Parallel()
				id := "last-scoped-" + kind + "-" + then
				path := projectAPIPath("/networking/security-groups/" + id)
				config := func(display, token string) string {
					return formatted(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  display_name = %q\n%s}\n", securityGroupType, id, display, tokenLine(token)))
				}
				if kind == "network" {
					path = projectAPIPath("/networking/networks/" + id)
					config = func(display, token string) string {
						return strings.Replace(evpnConfig(id, display), "  display_name", tokenLine(token)+"  display_name", 1)
					}
				}
				c := newCLIRun(t)
				recorder := newPipelineRecorder(t, endpoint)
				c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
				c.write(config("before", earlierToken))
				c.must("apply", "-auto-approve")
				tags := fakeTags(t, path)
				c.write(config("after", laterToken))
				gate := recorder.holdAcceptedWrite(t, http.MethodPatch, path)
				p := interruptedPost{c: c}
				p.start(t)
				defer close(gate.release)
				<-gate.accepted
				p.kill(t)
				if got := fakeTags(t, path); !maps.Equal(got, tags) || got[createTokenKey] != earlierToken {
					t.Errorf("the tags went from %v to %v", tags, got)
				}
				if then == "apply" {
					c.step("apply again", 0, "", "apply", "-auto-approve")
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				}
				c.step("destroy", 0, "", "destroy", "-auto-approve")
				awaitFakeGone(t, path)
			})
		}
	}
}

// TestAccCreateToken_WaitsForARunningOperation checks that the provider waits
// for a running operation before writing the token. It can send a name change
// while the cluster is busy.
func TestAccCreateToken_WaitsForARunningOperation(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	for _, display := range []string{"before", "after"} {
		t.Run("display="+display, func(t *testing.T) {
			t.Parallel()
			name := "last-busy-" + display
			c := newCLIRun(t)
			b := &busyObject{path: clusterAPIPath(name), busy: updatingRow}
			b.proxy(t, c)
			c.write(beforeTokenChange().config(name))
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, b.path)
			after := beforeTokenChange()
			after.display, after.token = display, laterToken
			c.write(after.config(name))
			b.left.Store(20)
			b.armed.Store(true)
			c.step("apply beside another operation", 0, "", "apply", "-auto-approve")
			want := int32(0) // The name can go out while the cluster is busy.
			if display == "after" {
				want = 1
			}
			if b.early.Load() != want || b.wrote.Load() != want+1 {
				t.Errorf("%d of %d writes went out while the cluster was busy, want %d of %d", b.early.Load(), b.wrote.Load(), want, want+1)
			}
			b.armed.Store(false)
			c.finishes(name, uid)
		})
	}
}

// A cluster kept as failed takes a new token, and stays failed.
func TestAccCreateToken_KeptFailedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "last-kept-failed"
	c := newCLIRun(t)
	failedOutside(t, name, createFails)
	const keep = "  on_failed = \"keep\"\n"
	c.write(importedFailed(name, createFails, keep))
	c.must("import", clusterType+".test", name)
	c.must("apply", "-auto-approve")
	c.write(importedFailed(name, createFails, keep+tokenLine(laterToken)))
	c.step("write the token", 0, "", "apply", "-auto-approve")
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	requireToken(t, name, laterToken)
	c.destroysCleanly(name)
}

// TestAccCreateToken_KeepsATagAddedDuringTheApply adds a tag while apply waits
// for a resize. The token write replaces the entire map and must preserve that
// tag.
func TestAccCreateToken_KeepsATagAddedDuringTheApply(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "last-newer-tag"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == path+"/scale" {
			tags := fakeTags(t, path)
			tags["owner"] = "somebody"
			mustSend(t, http.MethodPatch, path, string(mustJSON(t, map[string]any{"tags": tags})))
		}
		return nil
	}, nil)
	c.write(beforeTokenChange().config(name))
	c.must("apply", "-auto-approve")
	after := beforeTokenChange()
	after.workers, after.token = 3, laterToken
	c.write(after.config(name))
	c.step("apply", 0, "", "apply", "-auto-approve")
	if got := fakeTags(t, path)["owner"]; got != "somebody" {
		t.Errorf("the tag holds %q", got)
	}
	requireToken(t, name, laterToken)
	c.destroysCleanly(name)
}

// TestAccCreateToken_SavedPlanKeepsANewerName checks that applying a saved
// change to the token and another setting preserves a name changed by another
// client after planning.
func TestAccCreateToken_SavedPlanKeepsANewerName(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "last-newer-name"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	c.write(beforeTokenChange().config(name))
	c.must("apply", "-auto-approve")
	after := beforeTokenChange()
	after.workers, after.token = 3, laterToken
	c.write(after.config(name))
	saved := filepath.Join(c.dir, "saved")
	c.must("plan", "-out="+saved)
	mustSend(t, http.MethodPatch, path, `{"displayName":"newer"}`)
	c.step("apply the saved plan", 0, "", "apply", saved)
	if got := decodeFakeRow(t, path)["displayName"]; got != "newer" {
		t.Errorf("the name is %v, want newer", got)
	}
	requireToken(t, name, laterToken)
	c.destroysCleanly(name)
}
