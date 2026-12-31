//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	expansionNeverLands = "fake-expansion-fails"
	bothFail            = expansionNeverLands + " " + revokeFailsOnce
)

// resizeRun is one store behind a proxy that records each size sent, and can
// lose or hold the answer to the next update.
type resizeRun struct {
	*cliRun
	name, path string

	mu       sync.Mutex
	sizes    []int64
	lose     bool
	hold     chan struct{} // the next update's answer waits for this
	accepted chan struct{} // closed once that update was taken
	edit     func(row map[string]any)
}

func newResizeRun(t *testing.T, name string) *resizeRun {
	t.Helper()
	fakeOnly(t, markerOnly)
	r := &resizeRun{cliRun: newCLIRun(t), name: name, path: projectAPIPath("/storage/file-stores/" + name)}
	proxyClusterRequests(t, r.cliRun, r.answer, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPatch && req.URL.Path == r.path {
			r.record(req)
		}
		return false
	})
	return r
}

func (r *resizeRun) record(req *http.Request) {
	body, err := io.ReadAll(req.Body)
	var sent struct{ CapacityGiB int64 }
	if err != nil || json.Unmarshal(body, &sent) != nil {
		r.t.Errorf("reading an update: %v %s", err, body)
	}
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sizes = append(r.sizes, sent.CapacityGiB)
	r.edit = nil
}

func (r *resizeRun) answer(resp *http.Response) error {
	if resp.Request.URL.Path != r.path {
		return nil
	}
	r.mu.Lock()
	lose, hold, accepted, edit := r.lose, r.hold, r.accepted, r.edit
	if resp.Request.Method == http.MethodPatch {
		r.lose, r.hold = false, nil
	}
	r.mu.Unlock()
	if resp.Request.Method != http.MethodPatch {
		return editClusterRead(resp, r.path, func(row map[string]any) int {
			if edit != nil {
				edit(row)
			}
			return http.StatusOK
		})
	}
	if hold != nil {
		close(accepted)
		<-hold
	}
	if lose {
		return rewriteResponse(resp, http.StatusBadGateway, map[string]any{})
	}
	return nil
}

func (r *resizeRun) set(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

func (r *resizeRun) sent(size int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, got := range r.sizes {
		if got == size {
			count++
		}
	}
	return count
}

func (r *resizeRun) config(marker string, size int, consumers string) {
	r.write(formatted(fileStoreConfig(r.name, marker, size, consumers)))
}

func (r *resizeRun) apply(what string, code int, says string) {
	r.t.Helper()
	r.step(what, code, says, "apply", "-auto-approve")
}

// settledAt checks the final store size, verifies that the plan is empty, and
// checks that destroy succeeds.
func (r *resizeRun) settledAt(size int64) {
	r.t.Helper()
	if got := rowOf(r.t, r.path); got.CapacityGiB != size || got.Operation.Status != "succeeded" {
		r.t.Errorf("the store reads %d GiB and its operation %s, want %d and succeeded", got.CapacityGiB, got.Operation.Status, size)
	}
	r.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	r.must("destroy", "-auto-approve")
}

func (r *resizeRun) untilOperation(status string) {
	r.t.Helper()
	for range 80 {
		if rowOf(r.t, r.path).Operation.Status == status {
			return
		}
	}
	r.t.Fatalf("the store's operation never read %s", status)
}

// measured sets the store's usage in GiB through the test harness.
func (r *resizeRun) measured(gib string) {
	r.t.Helper()
	path := "/_harness/regions/" + accRegion + "/projects/" + accProject + "/file-stores/" + r.name + "/usage/" + gib
	req, err := http.NewRequest(http.MethodPost, endpoint+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fakeOwnerToken)
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		r.t.Fatalf("measuring the store: %s", resp.Status)
	}
}

// killedApply kills the CLI and its provider once the platform took the update.
func (r *resizeRun) killedApply() {
	r.t.Helper()
	hold, accepted := make(chan struct{}), make(chan struct{})
	r.set(func() { r.hold, r.accepted = hold, accepted })
	defer close(hold)
	_, err := r.runWithCoreFirstInterruption(func(cmd *exec.Cmd, exited <-chan struct{}) {
		select {
		case <-accepted:
			killInterruptedReplacementCoreFirst(r.t, cmd, exited, nil)
		case <-exited:
			r.t.Error("the apply ended before its update")
		case <-time.After(time.Minute):
			r.t.Error("the apply never sent an update")
			killInterruptedReplacementCoreFirst(r.t, cmd, exited, nil)
		}
	}, "apply", "-auto-approve", "-no-color")
	if err == nil {
		r.t.Fatal("the killed apply succeeded")
	}
}

// refusedBelowUsage checks that the platform rejects a size below current usage
// and that the error gives recovery steps that preserve the store.
func (r *resizeRun) refusedBelowUsage() {
	r.t.Helper()
	out, code := r.runCode("apply", "-auto-approve")
	_, refusal, found := strings.Cut(out, "Error: ")
	if code != 1 || !found || strings.Contains(refusal, "-replace") || strings.Contains(refusal, "destroy") {
		r.t.Errorf("a size below the store's usage exited %d:\n%s", code, out)
	}
	mustSay(r.t, "the refusal", refusal, "the store already holds", "Set it at or above the store's usage")
}

func (r *resizeRun) planNever(says string) {
	r.t.Helper()
	out, _ := r.runCode("plan")
	if flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " "); strings.Contains(flat, says) {
		r.t.Errorf("the plan says %q:\n%s", says, out)
	}
}

func TestAccFileStoreResize_LargerAfterAGrowthAndARemovalFail(t *testing.T) {
	t.Parallel()
	r := newResizeRun(t, "rs-larger")
	r.config(bothFail, 512, twoConsumers)
	r.must("apply", "-auto-approve")
	r.config(bothFail, 1024, oneConsumer)
	r.apply("grow and remove a consumer", 1, "")
	r.config(bothFail, 2048, oneConsumer)
	r.apply("a larger growth", 1, "STORAGE_ERROR")
	r.config(bothFail, 1024, oneConsumer)
	r.apply("the first growth again", 1, "STORAGE_ERROR")
	r.config(bothFail, 512, oneConsumer)
	r.apply("the size before both", 0, "")
	r.settledAt(512)
}

// TestAccFileStoreResize_KilledSecondGrowth interrupts a second expansion after
// the first took effect despite an interrupted apply. Usage now exceeds the
// original capacity.
func TestAccFileStoreResize_KilledSecondGrowth(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"lost", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := newResizeRun(t, "rs-kill2-"+mode)
			r.config("plain", 512, oneConsumer)
			r.must("apply", "-auto-approve")
			r.config("plain", 1024, oneConsumer)
			if mode == "lost" {
				r.set(func() { r.lose = true })
			} else {
				r.addEnv(provider.EnvVar("POLL_INTERVAL"), "5s")
				r.write(formatted(strings.Replace(fileStoreConfig(r.name, "plain", 1024, oneConsumer),
					"  capacity_gib", "  timeouts {\n    update = \"300ms\"\n  }\n  capacity_gib", 1)))
			}
			r.apply("the growth that stops early", 1, "")
			r.addEnv(provider.EnvVar("POLL_INTERVAL"), "50ms")
			r.untilOperation("succeeded")
			r.measured("700")
			r.config(expansionNeverLands, 2048, oneConsumer)
			r.killedApply()
			r.untilOperation("failed")
			r.planNever("back to 512")
			r.config(expansionNeverLands, 512, oneConsumer)
			r.refusedBelowUsage()
			r.config(expansionNeverLands, 1024, oneConsumer)
			r.apply("the size that landed", 0, "")
			r.settledAt(1024)
		})
	}
}

// TestAccFileStoreResize_OldPlanGoesBackAfterTheGrowthLands applies a decrease
// that the plan showed, after the expansion it goes back from has landed.
func TestAccFileStoreResize_OldPlanGoesBackAfterTheGrowthLands(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no refresh", "saved plan"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := newResizeRun(t, "rs-old-"+strings.Fields(mode)[0])
			r.config(expansionFailsOnce, 512, oneConsumer)
			r.must("apply", "-auto-approve")
			r.config(expansionFailsOnce, 1024, oneConsumer)
			r.apply("the growth that fails", 1, "STORAGE_ERROR")
			r.must("apply", "-refresh-only", "-auto-approve")
			args := []string{"apply", "-auto-approve", "-refresh=false"}
			if mode == "saved plan" {
				saved := filepath.Join(r.dir, "back")
				args = []string{"apply", saved}
				r.config(expansionFailsOnce, 512, oneConsumer)
				r.step("plan the way back", 0, "`capacity_gib` goes from 1024 to 512", "plan", "-out="+saved)
				mustSend(t, http.MethodPatch, r.path, `{"capacityGiB":1024}`)
			} else {
				r.killedApply()
				r.config(expansionFailsOnce, 512, oneConsumer)
			}
			r.untilOperation("succeeded")
			r.step("go back", 0, "", args...)
			r.settledAt(512)
		})
	}
}

// TestAccFileStoreResize_OldPlanKeepsAStoreThatGrew checks that a plan made
// before the store grew can't shrink it, because the plan never showed that.
func TestAccFileStoreResize_OldPlanKeepsAStoreThatGrew(t *testing.T) {
	t.Parallel()
	for mode, tc := range map[string]struct{ from, to int }{"rename": {512, 512}, "smaller": {1024, 512}} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := newResizeRun(t, "rs-stale-"+mode)
			r.config("plain", tc.from, oneConsumer)
			r.must("apply", "-auto-approve")
			saved := filepath.Join(r.dir, "stale")
			r.config("renamed", tc.to, oneConsumer)
			r.must("plan", "-out="+saved)
			mustSend(t, http.MethodPatch, r.path, `{"capacityGiB":2048}`)
			r.untilOperation("succeeded")
			before := r.sent(512)
			r.step("the old plan", 1, "has 2048 GiB of capacity and the plan asks for 512 GiB. Nothing was changed.", "apply", saved)
			if r.sent(512) != before {
				t.Error("the smaller size was sent")
			}
			r.step("plan again", 0, "`capacity_gib` goes from 2048 to 512", "plan")
			r.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

func TestAccFileStoreResize_KilledGrowthThatNeverLands(t *testing.T) {
	t.Parallel()
	r := newResizeRun(t, "rs-kill1")
	r.config(expansionNeverLands, 512, oneConsumer)
	r.must("apply", "-auto-approve")
	r.config(expansionNeverLands, 1024, oneConsumer)
	r.killedApply()
	r.untilOperation("failed")
	r.apply("the growth again", 1, "STORAGE_ERROR")
	r.config(expansionNeverLands, 512, oneConsumer)
	r.apply("go back", 0, "")
	r.settledAt(512)
}

// TestAccFileStoreResize_PlatformDecidesAfterAFailure checks that the platform
// decides whether the requested size is too small regardless of previously
// recorded sizes.
func TestAccFileStoreResize_PlatformDecidesAfterAFailure(t *testing.T) {
	t.Parallel()
	failed := func(t *testing.T, name string) *resizeRun {
		t.Helper()
		r := newResizeRun(t, name)
		r.config(expansionNeverLands, 512, oneConsumer)
		r.must("apply", "-auto-approve")
		r.config(expansionNeverLands, 1024, oneConsumer)
		r.apply("the growth that fails", 1, "STORAGE_ERROR")
		return r
	}
	t.Run("below the size before it", func(t *testing.T) {
		r := failed(t, "rs-below")
		r.config(expansionNeverLands, 256, oneConsumer)
		r.step("plan", 2, "`capacity_gib` goes from 1024 to 256", "plan", "-detailed-exitcode")
		r.apply("a size below both", 0, "")
		r.settledAt(256)
	})
	t.Run("below the usage", func(t *testing.T) {
		r := failed(t, "rs-usage")
		r.measured("300")
		r.config(expansionNeverLands, 256, oneConsumer)
		r.refusedBelowUsage()
		r.config(expansionNeverLands, 400, oneConsumer)
		r.apply("a size above the usage", 0, "")
		r.settledAt(400)
	})
}

func TestAccFileStoreResize_SettledStoreShrinks(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"refresh", "stale"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := newResizeRun(t, "rs-settled-"+mode)
			r.config("plain", 1024, oneConsumer)
			r.must("apply", "-auto-approve")
			r.measured("600")
			r.config("plain", 512, oneConsumer)
			r.refusedBelowUsage()
			r.config("plain", 700, oneConsumer)
			args := map[string][]string{"stale": {"-refresh=false"}}[mode]
			r.step("plan", 2, "`capacity_gib` goes from 1024 to 700", append([]string{"plan", "-detailed-exitcode"}, args...)...)
			r.step("apply", 0, "", append([]string{"apply", "-auto-approve"}, args...)...)
			r.settledAt(700)
		})
	}
}

// TestAccFileStoreResize_DestroyWithASmallerSize checks that the warning about
// a smaller size doesn't stop the plan Terraform makes before a destroy.
func TestAccFileStoreResize_DestroyWithASmallerSize(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		for _, args := range [][]string{{"destroy", "-auto-approve"}, {"destroy", "-auto-approve", "-refresh=false"}} {
			name := fmt.Sprintf("rs-gone-%t-%d", refused, len(args))
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newResizeRun(t, name)
				r.config("plain", 1024, twoConsumers)
				r.must("apply", "-auto-approve")
				r.config("plain", 512, twoConsumers)
				if refused {
					r.measured("600")
					r.refusedBelowUsage()
				}
				r.step("plan", 0, "`capacity_gib` goes from 1024 to 512", "plan")
				r.step("destroy", 0, "", args...)
			})
		}
	}
}

// grantFails simulates a successful expansion to 1024 followed by a failed
// grant. Reads report that failure until the next update.
func grantFails(row map[string]any) {
	if row["capacityGiB"] != float64(1024) || row["reconciling"] == true {
		return
	}
	if statuses, ok := row["consumerStatus"].([]any); ok {
		for _, status := range statuses {
			if entry, ok := status.(map[string]any); ok && entry["ref"] == "10.0.0.32" {
				entry["state"], entry["stateReason"] = "failed", "STORAGE_ERROR"
			}
		}
	}
	row["reconciling"] = true
	row["stateReason"], row["stateMessage"] = "STORAGE_ERROR", "storage_error (ref: fake-execution-3)"
	setOperation(row, "status", "failed")
}

func TestAccFileStoreResize_GrowthBesideAnotherChange(t *testing.T) {
	t.Parallel()
	for change, tc := range map[string]struct {
		marker, before, after string
		grantFails            bool
	}{
		"removal fails with it": {marker: bothFail, before: twoConsumers, after: oneConsumer},
		"only the removal":      {marker: revokeFailsOnce, before: twoConsumers, after: oneConsumer},
		"only the grant":        {marker: "plain", before: oneConsumer, after: twoConsumers, grantFails: true},
	} {
		for _, way := range []string{"back", "forward", "destroy"} {
			t.Run(change+"/"+way, func(t *testing.T) {
				t.Parallel()
				r := newResizeRun(t, "rs-"+strings.ReplaceAll(change, " ", "-")+"-"+way)
				r.config(tc.marker, 512, tc.before)
				r.must("apply", "-auto-approve")
				r.config(tc.marker, 1024, tc.after)
				if tc.grantFails {
					// The update that grows the store clears an edit set now.
					hold, accepted := make(chan struct{}), make(chan struct{})
					r.set(func() { r.hold, r.accepted = hold, accepted })
					go func() {
						<-accepted
						r.set(func() { r.edit = grantFails })
						close(hold)
					}()
				}
				r.apply("the change that fails", 1, "")
				r.planNever("in name only")
				if way == "destroy" {
					r.config(tc.marker, 512, tc.after)
					r.step("destroy", 0, "", "destroy", "-auto-approve")
					return
				}
				if way == "back" {
					r.config(tc.marker, 512, tc.before)
					r.apply("go back", 0, "")
					r.settledAt(512)
					return
				}
				if tc.marker == bothFail {
					r.apply("a growth that can't land", 1, "STORAGE_ERROR")
					r.config("plain", 1024, tc.after)
				}
				r.apply("go forward", 0, "")
				r.settledAt(1024)
			})
		}
	}
}

// TestAccFileStoreResize_KilledGrowthThatLands reverts the configured size
// while an expansion is running or after it completes. Both apply and destroy
// work from there.
func TestAccFileStoreResize_KilledGrowthThatLands(t *testing.T) {
	t.Parallel()
	for _, growth := range []string{"landed", "running"} {
		for _, command := range []string{"apply", "destroy"} {
			t.Run(growth+"/"+command, func(t *testing.T) {
				t.Parallel()
				r := newResizeRun(t, "rs-lands-"+growth+"-"+command)
				r.config("plain", 512, oneConsumer)
				r.must("apply", "-auto-approve")
				r.config("plain", 1024, oneConsumer)
				r.killedApply()
				if growth == "landed" {
					r.untilOperation("succeeded")
				}
				r.config("plain", 512, oneConsumer)
				if command == "apply" {
					r.step("go back", 0, "`capacity_gib` goes from 1024 to 512", command, "-auto-approve")
					r.settledAt(512)
					return
				}
				r.step("destroy", 0, "", command, "-auto-approve")
			})
		}
	}
}

// TestAccFileStoreResize_AdviceAfterAFailure checks that the plan's advice
// works even if the store never grew. The platform doesn't identify which part
// of the change failed.
func TestAccFileStoreResize_AdviceAfterAFailure(t *testing.T) {
	t.Parallel()
	t.Run("only a removal", func(t *testing.T) {
		t.Parallel()
		r := newResizeRun(t, "rs-advice-removal")
		r.config(revokeFailsOnce, 1024, twoConsumers)
		r.must("apply", "-auto-approve")
		r.config(revokeFailsOnce, 1024, oneConsumer)
		r.apply("the removal that fails", 1, "")
		r.planNever("set `capacity_gib` to a smaller size")
		r.step("plan", 2, "If you didn't raise it, leave it as it is.", "plan", "-detailed-exitcode")
		r.apply("the same size", 0, "")
		r.settledAt(1024)
	})
	t.Run("only a growth", func(t *testing.T) {
		t.Parallel()
		r := newResizeRun(t, "rs-advice-growth")
		r.config(expansionNeverLands, 512, oneConsumer)
		r.must("apply", "-auto-approve")
		r.config(expansionNeverLands, 1024, oneConsumer)
		r.apply("the growth that fails", 1, "STORAGE_ERROR")
		r.step("plan", 2, "If you raised `capacity_gib` and that keeps failing, set it back to the size before the expansion.",
			"plan", "-detailed-exitcode")
		r.config(expansionNeverLands, 512, oneConsumer)
		r.apply("the size before the expansion", 0, "")
		r.settledAt(512)
	})
}

// TestAccFileStoreResize_LargerAfterAGrowthLandsBesideAFailedRemoval checks a
// successful expansion paired with a failed removal. Usage now exceeds the
// store's original capacity.
func TestAccFileStoreResize_LargerAfterAGrowthLandsBesideAFailedRemoval(t *testing.T) {
	t.Parallel()
	r := newResizeRun(t, "rs-beside")
	r.config(revokeFailsOnce, 512, twoConsumers)
	r.must("apply", "-auto-approve")
	r.config(revokeFailsOnce, 1024, oneConsumer)
	r.apply("grow and remove a consumer", 1, "")
	r.measured("700")
	r.config(expansionNeverLands, 2048, oneConsumer)
	r.apply("a larger growth", 1, "STORAGE_ERROR")
	r.config(expansionNeverLands, 512, oneConsumer)
	r.refusedBelowUsage()
	r.config(expansionNeverLands, 1024, oneConsumer)
	r.apply("the size that landed", 0, "")
	r.settledAt(1024)
}

// TestAccFileStoreResize_DestroyAfterAFailure checks that a smaller configured
// size doesn't block the plan Terraform runs before destroy.
func TestAccFileStoreResize_DestroyAfterAFailure(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"failed", "killed", "refused"} {
		for _, args := range [][]string{{"destroy", "-auto-approve"}, {"destroy", "-auto-approve", "-refresh=false"}} {
			name := "rs-destroy-" + state + map[bool]string{true: "-stale"}[len(args) == 3]
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newResizeRun(t, name)
				r.config(expansionNeverLands, 512, oneConsumer)
				r.must("apply", "-auto-approve")
				r.config(expansionNeverLands, 1024, oneConsumer)
				if state == "killed" {
					r.killedApply()
					r.untilOperation("failed")
				} else {
					r.apply("the growth that fails", 1, "STORAGE_ERROR")
				}
				r.config(expansionNeverLands, 256, oneConsumer)
				if state == "refused" {
					r.measured("300")
					r.refusedBelowUsage()
				}
				r.step("destroy", 0, "", args...)
			})
		}
	}
}
