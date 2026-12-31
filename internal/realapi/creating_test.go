package realapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// serverLists answers the cluster and host group lists. Each reading takes the
// next state, and the last one stays. A state of "503" fails the reading.
type serverLists struct {
	clusters, hosts []string
	reads           int
}

func (l *serverLists) guard(t *testing.T) *createGuard {
	t.Helper()
	next := func(states []string, at int) string { return states[min(at, len(states)-1)] }
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		answer := func(key, id, state string) {
			if state == "503" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprintf(w, `{%q:[{"id":%q,"state":%q},{"id":"somebody-else","state":"creating"}]}`, key, id, state)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			_, _ = fmt.Fprint(w, `{"access_token":"token","token_type":"Bearer","expires_in":900}`)
		case strings.HasSuffix(r.URL.Path, "/compute/clusters"):
			answer("clusters", "run-cluster", next(l.clusters, l.reads))
			l.reads++
		case strings.HasSuffix(r.URL.Path, "/compute/instance-groups"):
			answer("instanceGroups", "run-hosts", next(l.hosts, l.reads-1))
		default:
			t.Errorf("the guard sent %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(api.Close)
	// Without retries a failed reading comes back at once.
	c, err := k0rdent.New(api.URL, k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("id", "guard-client-secret", nil)), k0rdent.WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return &createGuard{api: func() (*k0rdent.ClientWithResponses, error) { return c, nil }, region: "local", project: "demo",
		ours: func(id string) bool { return strings.HasPrefix(id, "run-") }, unread: time.Second, pause: time.Millisecond, say: t.Logf}
}

const stateWithACluster = `{"version":4,"resources":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","name":"this","instances":[{}]}]}`

// A cluster or a host group that's deleted while it's creating can take its
// servers with it, so every destroy waits, and leaves what doesn't settle.
func TestADestroyWaitsForWhatIsStillBeingCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the CLI stub uses /bin/sh")
	}
	settled := []string{"active"}
	for _, tc := range []struct {
		name            string
		clusters, hosts []string
		state           string
		reads           int // the least, or exactly one for a settled run
		destroyed       bool
		says            []string
	}{
		{"nothing creating", settled, settled, stateWithACluster, 1, true, nil},
		{"a failed cluster", []string{"failed"}, settled, stateWithACluster, 1, true, nil},
		{"a cluster that settles", []string{"creating", "creating", "active"}, settled, stateWithACluster, 3, true, nil},
		{"a growth that settles", []string{"updating", "active"}, settled, stateWithACluster, 2, true, nil},
		{"hosts that settle", settled, []string{"creating", "active"}, stateWithACluster, 2, true, nil},
		{"one lost reading", []string{"creating", "503", "active"}, settled, stateWithACluster, 3, true, nil},
		{"a cluster that never settles", []string{"creating"}, settled, stateWithACluster, 2, false, []string{"clusters run-cluster", NothingDestroyed}},
		{"hosts that never settle", settled, []string{"creating"}, stateWithACluster, 2, false, []string{"instance-groups run-hosts", NothingDestroyed}},
		{"never readable", []string{"503"}, settled, stateWithACluster, 2, false, []string{NothingDestroyed, "doesn't say"}},
		{"no state in the answer", []string{""}, settled, stateWithACluster, 2, false, []string{"clusters run-cluster", NothingDestroyed}},
		{"unrecognized state in the answer", []string{"reconciling"}, settled, stateWithACluster, 2, false, []string{"clusters run-cluster", NothingDestroyed}},
		{"a state without servers", []string{"creating"}, settled, `{"version":4,"resources":[{"mode":"data","type":"k0rdent_regions","name":"all","instances":[{}]}]}`, 0, true, nil},
		{"an unreadable state", []string{"creating"}, settled, "{", 2, false, []string{NothingDestroyed}},
	} {
		for _, runner := range []string{"walkthrough", "storage"} {
			t.Run(tc.name+"/"+runner, func(t *testing.T) {
				t.Setenv(createWaitVariable, "1")
				dir := t.TempDir()
				write(t, filepath.Join(dir, "terraform.tfstate"), tc.state)
				bin := testTerraformCLI(t, stub(t, t.TempDir(), "tf", `[ "$1" != destroy ] || echo destroy >> `+filepath.Join(dir, "calls")))
				var out bytes.Buffer
				lists := &serverLists{clusters: tc.clusters, hosts: tc.hosts}
				guard, o := lists.guard(t), newOutput(&out, &out)
				said, passed := "", false
				if runner == "storage" {
					s := &storage{o: o, bin: bin, dir: dir, run: dir, creates: guard}
					passed = s.destroyAll(t.Context(), "destroy.txt") == 0
					said = out.String()
				} else {
					r := &tfRun{o: o, bin: bin, dir: dir, results: filepath.Join(dir, "results"), hardware: true, creates: guard}
					passed = r.step(t.Context(), "destroy", dir, tfAction{operation: tfDestroy}) == nil
					said = readText(r.results)
				}
				destroyed := readText(filepath.Join(dir, "calls")) != ""
				if destroyed != tc.destroyed || passed != tc.destroyed {
					t.Errorf("destroyed %t and passed %t, want %t\n%s", destroyed, passed, tc.destroyed, out.String())
				}
				if tc.reads < 2 && lists.reads != tc.reads || lists.reads < tc.reads {
					t.Errorf("read the lists %d times, want %d", lists.reads, tc.reads)
				}
				for _, want := range tc.says {
					if !strings.Contains(said, want) {
						t.Errorf("the run doesn't say %q:\n%s", want, said)
					}
				}
			})
		}
	}
}

func TestStorageRechecksBeforeTargetedDestroy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the CLI stub uses /bin/sh")
	}
	t.Setenv(createWaitVariable, "1")
	dir := t.TempDir()
	write(t, filepath.Join(dir, "terraform.tfstate"), stateWithACluster)
	bin := testTerraformCLI(t, stub(t, t.TempDir(), "tf", `
case "$1:$*" in
  destroy:*'-target='*) echo targeted >> calls ;;
  destroy:*) echo full >> calls; exit 1 ;;
esac`))
	lists := &serverLists{clusters: []string{"active", "updating"}, hosts: []string{"active"}}
	var out bytes.Buffer
	s := &storage{o: newOutput(&out, &out), bin: bin, dir: dir, run: dir, creates: lists.guard(t)}
	if got := s.destroyAll(t.Context(), "destroy.txt"); got != 2 {
		t.Errorf("destroy result = %d, want the busy cluster left", got)
	}
	if got := readText(filepath.Join(dir, "calls")); got != "full\n" {
		t.Errorf("destroy calls = %q, want only the initial full destroy", got)
	}
	if got := readText(filepath.Join(dir, "destroy.txt")); !strings.Contains(got, "clusters run-cluster") || !strings.Contains(got, NothingDestroyed) {
		t.Errorf("destroy log did not name the leftover cluster:\n%s", got)
	}
}

func TestWalkthroughRechecksBeforeDestroyRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the CLI stub uses /bin/sh")
	}
	t.Setenv(createWaitVariable, "1")
	dir := t.TempDir()
	write(t, filepath.Join(dir, "terraform.tfstate"), stateWithACluster)
	bin := testTerraformCLI(t, stub(t, t.TempDir(), "tf", `
if [ -f calls ]; then echo "$1" >> calls; exit 0; fi
echo "$1" >> calls
printf '%s' '`+quotaBusy+`'
exit 1`))
	lists := &serverLists{clusters: []string{"active", "updating"}, hosts: []string{"active"}}
	var out bytes.Buffer
	r := &tfRun{o: newOutput(&out, &out), dir: dir, bin: bin, results: filepath.Join(dir, "results"), hardware: true,
		creates: lists.guard(t), readRetry: retryWindow{limit: 5 * time.Second, pause: time.Millisecond}}
	err := r.step(t.Context(), "destroy", dir, tfAction{operation: tfDestroy})
	if got := readText(filepath.Join(dir, "calls")); got != "destroy\n" {
		t.Errorf("destroy calls = %q, want only the initial destroy", got)
	}
	if err == nil || !strings.Contains(err.Error(), "clusters run-cluster") || !strings.Contains(err.Error(), NothingDestroyed) {
		t.Errorf("destroy returned %v, want the busy cluster named and left", err)
	}
}

// The cleanup follows the run's own destroy, and shouldn't wait as long again.
func TestTheSecondWaitForAStuckCreateOnlyLooks(t *testing.T) {
	t.Setenv(createWaitVariable, "1")
	guard := (&serverLists{clusters: []string{"creating"}, hosts: []string{"active"}}).guard(t)
	if err := guard.settled(t.Context()); err == nil {
		t.Fatal("a stuck create settled")
	}
	start := time.Now()
	if err := guard.settled(t.Context()); err == nil || time.Since(start) > 500*time.Millisecond {
		t.Errorf("the second look returned %v after %s", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := guard.settled(ctx); err != errStopped {
		t.Errorf("a stopped wait returned %v", err)
	}
}

func TestOnlyTheLandscapeSideWaitsForCreates(t *testing.T) {
	guard := &createGuard{}
	hw := &hwRun{r: &tfRun{creates: guard}}
	side := hw.runners(tools{})
	if side("fake", "", "", "", 0).creates != nil || side("real", "", "", "", 0).creates != guard {
		t.Error("the fake side waits for creates, or the landscape side doesn't")
	}
}
