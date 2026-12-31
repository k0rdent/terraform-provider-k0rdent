package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// releaseRun drives one group with three workers through named releases, and
// counts the scale requests that Terraform sends.
type releaseRun struct {
	*cliRun
	name, path string
	scales     atomic.Int32
	loseAnswer atomic.Bool // the next release is accepted, and its answer is lost
	delay      atomic.Bool // the next release gets no answer and stays on its way
	refuseNext atomic.Bool // the next release is refused with an answer
	late       atomic.Pointer[string]
	landAt     atomic.Int32 // the host list, counted down from here, before which the delayed release lands
	sentAt     atomic.Pointer[time.Time]
	extra      string // more arguments for the group
}

func newReleaseRun(t *testing.T, name string) (*releaseRun, []string) {
	t.Helper()
	fakeOnly(t, "it deprovisions hosts and releases them")
	r := &releaseRun{
		cliRun: newCLIRun(t), name: name,
		path: instanceGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": name}),
	}
	proxyClusterRequests(t, r.cliRun, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/instances") && req.URL.Query().Get("instanceGroupId") == name &&
			r.landAt.Load() > 0 && r.landAt.Add(-1) == 0 {
			r.lands(http.StatusOK)
		}
		if req.Method != http.MethodPost || req.URL.Path != r.path+"/scale" {
			return false
		}
		r.scales.Add(1)
		r.sentAt.Store(new(time.Now()))
		if r.refuseNext.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			if _, err := io.WriteString(w, `{"code":"FORBIDDEN","message":"not allowed"}`); err != nil {
				t.Errorf("answer the release: %v", err)
			}
			return true
		}
		if r.delay.CompareAndSwap(true, false) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Errorf("read the release: %v", err)
			}
			r.late.Store(new(string(body)))
			w.WriteHeader(http.StatusGatewayTimeout)
			return true
		}
		if !r.loseAnswer.CompareAndSwap(true, false) {
			return false
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("read the release: %v", err)
		}
		if code, raw := sendFake(t, http.MethodPost, r.path+"/scale", string(body)); code != http.StatusOK {
			t.Errorf("release: %d %s", code, raw)
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		return true
	})
	r.configure(3)
	r.destroyOnCleanup()
	r.must("apply", "-auto-approve")
	workers := r.workers()
	if len(workers) != 3 {
		t.Fatalf("want three workers, got %v", workers)
	}
	return r, workers
}

func (r *releaseRun) configure(size int, release ...string) {
	r.t.Helper()
	named := "{}"
	if len(release) > 0 {
		named = fmt.Sprintf(`{ %q = ["%s"] }`, accWorkerPool, strings.Join(release, `", "`))
	}
	r.write(fmt.Sprintf(`
resource %q "test" {
  id                = %q
  cluster_type      = %q
  node_pool         = { %q = { size = %d } }
  release_instances = %s
%s}
`, instanceGroupType, r.name, clusterTypeRef, accWorkerPool, size, named, r.extra))
}

func (r *releaseRun) workers() []string {
	r.t.Helper()
	code, raw := sendFake(r.t, http.MethodGet, strings.TrimSuffix(r.path, "/instance-groups/"+r.name)+
		"/instances?instanceGroupId="+r.name+"&nodePool="+accWorkerPool+"&limit=200", "")
	var page struct{ Instances []struct{ ID string } }
	if code != http.StatusOK || json.Unmarshal(raw, &page) != nil {
		r.t.Fatalf("list the workers: %d %s", code, raw)
	}
	ids := make([]string, 0, len(page.Instances))
	for _, host := range page.Instances {
		ids = append(ids, host.ID)
	}
	slices.Sort(ids)
	return ids
}

// outside changes the group without Terraform and waits until it settles.
func (r *releaseRun) outside(verb, field string, ids ...string) {
	r.t.Helper()
	body, err := json.Marshal(map[string][]string{field: ids})
	if err != nil {
		r.t.Fatal(err)
	}
	if code, raw := sendFake(r.t, http.MethodPost, r.path+"/"+verb, string(body)); code/100 != 2 {
		r.t.Fatalf("%s %v: %d %s", verb, ids, code, raw)
	}
	// Each read moves the fake on, so the group settles in a few of them.
	for range 50 {
		var group struct{ State string }
		if code, raw := sendFake(r.t, http.MethodGet, r.path, ""); code != http.StatusOK || json.Unmarshal(raw, &group) != nil {
			r.t.Fatalf("read the group: %d %s", code, raw)
		}
		if group.State == "active" {
			return
		}
	}
	r.t.Fatalf("the group did not settle after %s", verb)
}

func (r *releaseRun) deprovision(ids ...string) {
	r.t.Helper()
	r.outside("deprovision", "instances", ids...)
}

// refuse attempts to release a host that still has a running workload. The
// provider must reject the release without sending a scale request.
func (r *releaseRun) refuse(host string) {
	r.t.Helper()
	r.configure(2, host)
	out, code := r.runCode("apply", "-auto-approve")
	if code != 1 || r.scales.Load() != 0 {
		r.t.Fatalf("a running host must fail with nothing sent, got exit %d and %d scale requests:\n%s", code, r.scales.Load(), out)
	}
	mustSay(r.t, "running host", out, "not_provisioned")
}

func (r *releaseRun) settled(scales int32, want ...string) {
	r.t.Helper()
	if got := r.workers(); !slices.Equal(got, want) || r.scales.Load() != scales {
		r.t.Fatalf("workers %v after %d scale requests, want %v after %d", got, r.scales.Load(), want, scales)
	}
	r.must("plan", "-detailed-exitcode")
}

func TestAccInstanceGroup_ReleaseAfterALateDeprovision(t *testing.T) {
	t.Parallel()
	r, workers := newReleaseRun(t, "acc-group-release-late")
	r.refuse(workers[1])
	r.deprovision(workers[1])
	r.must("apply", "-auto-approve")
	r.settled(1, workers[0], workers[2])
}

func TestAccInstanceGroup_ReleaseSavedPlanAfterADeprovision(t *testing.T) {
	t.Parallel()
	r, workers := newReleaseRun(t, "acc-group-release-saved")
	r.configure(2, workers[1])
	r.must("plan", "-out=release.tfplan")
	// Deprovisioning a second host changes the group but leaves that host in the
	// pool.
	r.deprovision(workers[1])
	r.deprovision(workers[0])
	r.must("apply", "release.tfplan")
	r.settled(1, workers[0], workers[2])
}

func TestAccInstanceGroup_ReleaseRecoversAfterCatalogReturnsBounds(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-release-catalog-outage"
	r := &releaseRun{
		cliRun: newCLIRun(t), name: name,
		path: poolComputeCollection("instance-groups") + "/" + name,
	}
	var catalogStatus, unavailableReads atomic.Int32
	proxyClusterRequests(t, r.cliRun, nil, func(w http.ResponseWriter, req *http.Request) bool {
		status := int(catalogStatus.Load())
		if req.Method != http.MethodGet || !strings.HasPrefix(req.URL.Path, clusterTypeRef+"/versions/") || status == 0 {
			return false
		}
		unavailableReads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		body := map[string]any{}
		if status != http.StatusOK {
			body["error"] = map[string]any{"code": status, "message": http.StatusText(status)}
		}
		writeAcceptanceFixture(t, w, body)
		return true
	})
	r.configure(3)
	r.destroyOnCleanup()
	r.must("apply", "-auto-approve")
	workers := r.workers()
	if len(workers) != 3 {
		t.Fatalf("want three workers, got %v", workers)
	}
	r.deprovision(workers[1])
	scales := countRequests(t, http.MethodPost, r.path+"/scale")

	r.configure(2, workers[1])
	for _, tc := range []struct {
		status int
		access bool
	}{
		{http.StatusUnauthorized, true},
		{http.StatusForbidden, true},
		{http.StatusInternalServerError, false},
		{http.StatusServiceUnavailable, false},
		{http.StatusOK, false},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			catalogStatus.Store(int32(tc.status))
			unavailableReads.Store(0)
			out, code := r.runCode("apply", "-auto-approve")
			if code != 1 || unavailableReads.Load() == 0 {
				t.Errorf("apply exited %d after %d catalog reads, want 1 and at least one read:\n%s", code, unavailableReads.Load(), out)
			}
			mustSay(t, "release refusal", out, "Could not check the node pool bounds",
				"Plan and apply again once the catalog returns the node pool bounds.", "terraform destroy")
			if tc.access {
				mustSay(t, "release refusal", out, "Check that the provider's credential can read that ClusterType version.")
			} else {
				mustNotSay(t, "release refusal", out, "credential")
			}
			scales(0)
			if got := r.workers(); !slices.Equal(got, workers) {
				t.Errorf("workers after the refusal are %v, want %v", got, workers)
			}
		})
	}

	catalogStatus.Store(0)
	r.must("plan", "-out=release.tfplan")
	r.must("apply", "release.tfplan")
	scales(1)
	if got, want := r.workers(), []string{workers[0], workers[2]}; !slices.Equal(got, want) {
		t.Errorf("workers after the retry are %v, want %v", got, want)
	}
	catalogStatus.Store(http.StatusForbidden)
	r.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.cliRun)
}

// TestAccInstanceGroup_ReleaseIsSentOnce simulates a run killed after the
// platform accepted a release but before Terraform saved it. Restoring the
// earlier state file removes the record of the release.
func TestAccInstanceGroup_ReleaseIsSentOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ refusedBefore, loseAnswer, killed bool }{
		"answer lost":                                 {loseAnswer: true},
		"killed after the request":                    {loseAnswer: true, killed: true},
		"killed after the release":                    {killed: true},
		"refused, then killed after the request":      {refusedBefore: true, loseAnswer: true, killed: true},
		"refused, then the answer to a retry is lost": {refusedBefore: true, loseAnswer: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, workers := newReleaseRun(t, "acc-group-release-"+strings.NewReplacer(" ", "-", ",", "").Replace(name))
			if tc.refusedBefore {
				r.refuse(workers[1])
			}
			r.deprovision(workers[1])
			r.configure(2, workers[1])
			r.must("plan", "-out=release.tfplan")
			statePath := filepath.Join(r.dir, "terraform.tfstate")
			before, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			r.loseAnswer.Store(tc.loseAnswer)
			if out, ok := r.run("apply", "release.tfplan"); ok == tc.loseAnswer {
				t.Fatalf("apply with a lost answer %t succeeded %t:\n%s", tc.loseAnswer, ok, out)
			}
			if tc.killed {
				writeFile(t, statePath, string(before))
				again, _ := r.run("apply", "release.tfplan")
				t.Logf("the same saved plan again:\n%s", again)
			}
			r.must("apply", "-auto-approve")
			r.settled(1, workers[0], workers[2])
		})
	}
}

func TestAccInstanceGroup_ReleaseAfterRestoringTheConfiguration(t *testing.T) {
	t.Parallel()
	r, workers := newReleaseRun(t, "acc-group-release-restored")
	r.refuse(workers[1])
	r.configure(3)
	r.must("apply", "-auto-approve")
	r.settled(0, workers...)
	r.deprovision(workers[1], workers[2])
	r.configure(2, workers[1])
	r.must("apply", "-auto-approve")
	r.settled(1, workers[0], workers[2])
	r.configure(1, workers[2])
	r.must("apply", "-auto-approve")
	r.settled(2, workers[0])
}

func TestAccInstanceGroup_ReleaseAfterAnotherHostLeft(t *testing.T) {
	t.Parallel()
	r, workers := newReleaseRun(t, "acc-group-release-other")
	r.refuse(workers[1])
	r.deprovision(workers[0])
	r.outside("scale", "instancesToDelete", workers[0])
	// The group already has the planned size, so the named host stays.
	r.must("apply", "-auto-approve")
	r.settled(0, workers[1], workers[2])
	r.deprovision(workers[1])
	r.configure(1, workers[1])
	r.must("apply", "-auto-approve")
	r.settled(1, workers[2])
}

func TestAccInstanceGroup_ReleaseEmptiesAPool(t *testing.T) {
	t.Parallel()
	r, workers := newReleaseRun(t, "acc-group-release-all")
	r.deprovision(workers...)
	r.configure(0, workers...)
	r.must("apply", "-auto-approve")
	r.settled(1)
}
