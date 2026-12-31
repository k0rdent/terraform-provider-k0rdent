package acceptance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// newLateReleaseRun leaves a release of the first worker on its way to the
// platform, and names the second worker in its place.
func newLateReleaseRun(t *testing.T, name string) (*releaseRun, []string) {
	t.Helper()
	r, workers := newReleaseRun(t, name)
	writeFile(t, filepath.Join(r.dir, "other.tf"), fmt.Sprintf(`
resource %q "other" {
  id           = %q
  cluster_type = %q
  node_pool    = { %q = { size = 1 } }
}
`, instanceGroupType, name+"-other", clusterTypeRef, accWorkerPool))
	r.must("apply", "-auto-approve")
	r.deprovision(workers[0], workers[1])
	r.configure(2, workers[0])
	r.delay.Store(true)
	if out, ok := r.run("apply", "-auto-approve"); ok {
		t.Fatalf("a release without an answer succeeded:\n%s", out)
	}
	r.configure(2, workers[1])
	return r, workers
}

// recordedAt changes when the release without an answer was sent.
func (r *releaseRun) recordedAt(at time.Time) {
	r.t.Helper()
	address := instanceGroupType + ".test"
	private := r.privateState(address)
	var releases []map[string]any
	if err := json.Unmarshal(private["unanswered_releases"], &releases); err != nil || len(releases) != 1 {
		r.t.Fatalf("want one recorded release, got %s", private["unanswered_releases"])
	}
	releases[0]["at"] = at
	private["unanswered_releases"] = mustJSON(r.t, releases)
	editStateInstance(r.t, r.cliRun, address, func(instance map[string]json.RawMessage) {
		instance["private"] = mustJSON(r.t, base64.StdEncoding.EncodeToString(mustJSON(r.t, private)))
	})
}

// lands delivers the delayed release and waits until the group settles.
func (r *releaseRun) lands(want int) {
	r.t.Helper()
	code, raw := sendFake(r.t, http.MethodPost, r.path+"/scale", *r.late.Load())
	if code != want {
		r.t.Fatalf("the late release: %d %s, want %d", code, raw, want)
	}
	for range 10 {
		sendFake(r.t, http.MethodGet, r.path, "")
	}
}

func (r *releaseRun) otherIsWhole() {
	r.t.Helper()
	other := releaseRun{cliRun: r.cliRun, name: r.name + "-other", path: r.path + "-other"}
	if hosts := other.workers(); len(hosts) != 1 {
		r.t.Fatalf("the other group holds %v, want one worker", hosts)
	}
}

// Terraform plans again during the apply, so the first host lists come from
// that plan. The later ones come from the update and its polls.
func TestAccInstanceGroup_LateReleaseLandsDuringTheApply(t *testing.T) {
	t.Parallel()
	for _, list := range []int32{1, 2, 3, 4, 5, 6, 8} {
		t.Run(fmt.Sprint(list), func(t *testing.T) {
			t.Parallel()
			r, workers := newLateReleaseRun(t, fmt.Sprintf("acc-group-late-lands-%d", list))
			out := r.must("plan", "-out=other.tfplan")
			mustSay(t, "a release beside one still on its way", out, "The apply waits for an earlier release", workers[0])
			r.landAt.Store(list)
			out, ok := r.run("apply", "other.tfplan")
			switch {
			case ok:
				mustSay(t, "the earlier release was carried out", out, "carried out an earlier release", workers[1])
			case list == 2:
				// It landed between the plan's reads of the group and its hosts.
				mustSay(t, "a host left during the plan", out, "would replace this instance group")
				r.must("apply", "-auto-approve")
			default:
				t.Fatalf("the apply failed:\n%s", out)
			}
			r.settled(1, workers[1], workers[2])
			r.otherIsWhole()
		})
	}
}

func TestAccInstanceGroup_LateReleaseLandedBefore(t *testing.T) {
	t.Parallel()
	r, workers := newLateReleaseRun(t, "acc-group-late-landed")
	r.lands(http.StatusOK)
	r.must("apply", "-auto-approve")
	r.settled(1, workers[1], workers[2])
	r.otherIsWhole()
}

func TestAccInstanceGroup_LateReleaseNeverLands(t *testing.T) {
	t.Parallel()
	r, workers := newLateReleaseRun(t, "acc-group-late-never")
	ends := time.Now().Add(20 * time.Second)
	r.recordedAt(ends.Add(-15 * time.Minute))
	r.must("apply", "-auto-approve")
	if sent := *r.sentAt.Load(); sent.Before(ends) {
		t.Fatalf("the second release was sent %s too early", ends.Sub(sent))
	}
	r.settled(2, workers[0], workers[2])
	r.otherIsWhole()
}

func TestAccInstanceGroup_LateReleaseOutlastsTheTimeout(t *testing.T) {
	t.Parallel()
	r, workers := newLateReleaseRun(t, "acc-group-late-timeout")
	r.extra = "  timeouts {\n    update = \"5s\"\n  }\n"
	r.configure(2, workers[1])
	out, ok := r.run("apply", "-auto-approve")
	if ok || r.scales.Load() != 1 {
		t.Fatalf("a wait past the timeout: succeeded %t after %d scale requests:\n%s", ok, r.scales.Load(), out)
	}
	mustSay(t, "a wait past the timeout", out, "didn't answer an earlier request to release instances", workers[0], "Apply again")
	r.recordedAt(time.Now().Add(-time.Hour))
	r.must("apply", "-auto-approve")
	r.settled(2, workers[0], workers[2])
	r.otherIsWhole()
}

func TestAccInstanceGroup_LateReleaseIsNamedAgain(t *testing.T) {
	t.Parallel()
	r, workers := newLateReleaseRun(t, "acc-group-late-again")
	r.configure(2, workers[0])
	r.must("apply", "-auto-approve")
	r.lands(http.StatusGone)
	r.settled(2, workers[1], workers[2])
	// The first host is gone, so its late request no longer counts.
	r.configure(1, workers[1])
	r.must("apply", "-auto-approve")
	r.settled(3, workers[2])
	r.otherIsWhole()
}

func TestAccInstanceGroup_LateReleaseDoesNotStopDestroy(t *testing.T) {
	t.Parallel()
	r, _ := newLateReleaseRun(t, "acc-group-late-destroy")
	r.must("destroy", "-auto-approve", "-target="+instanceGroupType+".test")
	if code, raw := sendFake(t, http.MethodGet, r.path, ""); code != http.StatusNotFound {
		t.Fatalf("the destroyed group: %d %s", code, raw)
	}
	r.otherIsWhole()
}

// An interrupt ends the wait at once. Nothing is sent, and the next apply still
// knows about the earlier release.
func TestAccInstanceGroup_LateReleaseWaitIsInterrupted(t *testing.T) {
	t.Parallel()
	r, workers := newLateReleaseRun(t, "acc-group-late-interrupt")
	apply := r.command("apply", "-auto-approve", "-no-color")
	logPath := filepath.Join(t.TempDir(), "provider.log")
	apply.Env = append(apply.Env, "TF_LOG_PROVIDER=WARN", "TF_LOG_PATH="+logPath)
	var out strings.Builder
	apply.Stdout, apply.Stderr = &out, &out
	if err := apply.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if apply.ProcessState == nil {
			stopped := apply.Process.Kill()
			t.Logf("stopping the apply returned %v, and it exited with %v:\n%s", stopped, apply.Wait(), out.String())
		}
	}()
	// The provider logs this only after the wait has found the earlier release still pending.
	const waiting = "waiting before a release, because the platform"
	if !testwait.Within(t.Context(), 2*time.Minute, 100*time.Millisecond, func(context.Context) bool {
		log, err := os.ReadFile(logPath)
		return err == nil && strings.Contains(string(log), waiting)
	}) {
		t.Fatalf("the apply never logged %q", waiting)
	}
	t.Logf("the provider logged %q before SIGINT", waiting)
	if err := apply.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	stopped := time.Now()
	if err := apply.Wait(); err == nil || time.Since(stopped) > 30*time.Second || r.scales.Load() != 1 {
		t.Fatalf("the interrupted apply ended with %v after %s and %d scale requests:\n%s", err, time.Since(stopped), r.scales.Load(), out.String())
	}
	t.Logf("interrupted while waiting:\n%s", out.String())
	mustSay(t, "the interrupted wait", out.String(), "didn't answer an earlier request to release instances", workers[0], "Apply again")
	r.recordedAt(time.Now().Add(-time.Hour))
	r.must("apply", "-auto-approve")
	r.settled(2, workers[0], workers[2])
	r.otherIsWhole()
}

// Only a release of other hosts waits. The short timeout makes any wait fail.
func TestAccInstanceGroup_LateReleaseDoesNotDelayGrowth(t *testing.T) {
	t.Parallel()
	r, _ := newLateReleaseRun(t, "acc-group-late-growth")
	r.extra = "  description = \"larger\"\n  timeouts {\n    update = \"1m\"\n  }\n"
	r.configure(4)
	r.must("apply", "-auto-approve")
	if hosts := r.workers(); len(hosts) != 4 || r.scales.Load() != 2 {
		t.Fatalf("workers %v after %d scale requests, want 4 after 2", hosts, r.scales.Load())
	}
	r.otherIsWhole()
}

func TestAccInstanceGroup_RefusedReleaseDoesNotDelayTheNext(t *testing.T) {
	t.Parallel()
	r, workers := newReleaseRun(t, "acc-group-late-refused")
	r.deprovision(workers[0], workers[1])
	r.extra = "  timeouts {\n    update = \"1m\"\n  }\n"
	r.configure(2, workers[0])
	r.refuseNext.Store(true)
	if out, ok := r.run("apply", "-auto-approve"); ok {
		t.Fatalf("a refused release succeeded:\n%s", out)
	}
	r.configure(2, workers[1])
	r.must("apply", "-auto-approve")
	r.settled(2, workers[0], workers[2])
}
