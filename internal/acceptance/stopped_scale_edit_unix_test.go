//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// besideScale are the edits that can come with a new size. Each makes the apply
// write to the cluster, or read it again, before it scales.
var besideScale = []struct {
	name    string
	patches bool // It goes out in a PATCH before the scale.
	set     func(config string, s clusterChange, size int) string
}{
	{"storage", true, changedCluster(func(s *clusterChange) { s.storage = 200 })},
	{"groups", true, changedCluster(func(s *clusterChange) { s.grouped = true })},
	{"name", true, changedCluster(func(s *clusterChange) { s.display = "after" })},
	{"token", false, changedCluster(func(s *clusterChange) { s.token = laterToken })},
	{"version", false, changedCluster(func(s *clusterChange) { s.version = 4 })},
	{"tags", true, func(name string, s clusterChange, size int) string {
		s.workers = size
		return strings.Replace(s.config(name), "  display_name ", "  tags = { team = \"a\" }\n  display_name ", 1)
	}},
	{"labels", true, func(name string, s clusterChange, size int) string {
		s.workers = size
		return strings.Replace(s.config(name), "{ node_count", "{ labels = { role = \"q\" }, node_count", 1)
	}},
}

func changedCluster(change func(*clusterChange)) func(string, clusterChange, int) string {
	return func(name string, s clusterChange, size int) string {
		s.workers = size
		change(&s)
		return s.config(name)
	}
}

// scaleOutside simulates a completed resize by another caller.
func scaleOutside(t *testing.T, path, pool string, size int) {
	t.Helper()
	untilState(t, path, "active")
	mustSend(t, http.MethodPost, path+"/scale", workersScale(pool, size))
	untilState(t, path, "active")
}

func workersScale(pool string, size int) string {
	return fmt.Sprintf(`{"nodePools":[{"id":%q,"nodeCount":%d}]}`, pool, size)
}

// editAfterStop records the initial and target sizes of an interrupted resize,
// the new size requested alongside another edit, and the size set by another
// caller.
type editAfterStop struct {
	name                        string
	from, stopped, then, theirs int
	finishes                    bool
}

// TestAccStoppedScale_ThenAnotherSizeBesideAnotherEdit checks a saved plan made
// while the platform is still resizing a pool after an interrupted apply.
// Changing the size again alongside another setting mustn't reverse the planned
// direction or overwrite another caller's resize.
func TestAccStoppedScale_ThenAnotherSizeBesideAnotherEdit(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for i, edit := range besideScale {
		for _, tc := range []editAfterStop{
			{name: "grows on", from: 2, stopped: 3, then: 4, finishes: true},
			{name: "shrinks on", from: 6, stopped: 5, then: 4, finishes: true},
			{name: "keeps it", from: 2, stopped: 3, then: 3, finishes: true},
			{name: "past the growth", from: 2, stopped: 5, then: 3},
			{name: "past the shrink", from: 6, stopped: 2, then: 4},
			{name: "theirs past the growth", from: 2, stopped: 3, then: 4, theirs: 7},
			{name: "theirs past the shrink", from: 6, stopped: 5, then: 4, theirs: 2},
		} {
			for _, reads := range []int{0, 1, 2, 12} {
				t.Run(fmt.Sprintf("%s/%s/%d", edit.name, tc.name, reads), func(t *testing.T) {
					t.Parallel()
					tc.run(t, fmt.Sprintf("stopedit-%d-%s-%d", i, strings.ReplaceAll(tc.name, " ", "-"), reads), edit.set, reads, false)
				})
			}
			if tc.theirs != 0 && edit.patches {
				t.Run(edit.name+"/"+tc.name+"/between two writes", func(t *testing.T) {
					t.Parallel()
					tc.run(t, fmt.Sprintf("stopedit-%d-%s-w", i, strings.ReplaceAll(tc.name, " ", "-")), edit.set, 0, true)
				})
			}
		}
	}
}

func (tc editAfterStop) run(t *testing.T, name string, edit func(string, clusterChange, int) string, reads int, between bool) {
	t.Helper()
	path, before := clusterAPIPath(name), beforeTokenChange()
	before.version, before.workers = 1, tc.from
	c := newCLIRun(t)
	h := holdOperation(t, c, name, false, scaleRequest)
	c.write(before.config(name))
	c.must("apply", "-auto-approve")
	stopped := before
	stopped.workers = tc.stopped
	h.stop(t, c, stopped.config(name), syscall.SIGTERM)
	c.write(formatted(edit(name, before, tc.then)))
	saved := filepath.Join(c.dir, "saved")
	c.must("plan", "-out="+saved)

	theirs := func() {
		if tc.theirs != 0 {
			scaleOutside(t, path, "workers", tc.theirs)
		}
	}
	h.settlesAfter(reads)
	switch {
	case between:
		untilState(t, path, "active")
		h.patched = theirs
	case reads == 0:
		untilState(t, path, "active")
		theirs()
	default:
		h.landed = theirs
	}
	writes := len(h.sent)
	want := []string{workersScale("workers", tc.then)}
	if tc.finishes {
		c.step("apply the saved plan", 0, "", "apply", saved)
		if tc.then == tc.stopped {
			want = nil
		}
	} else {
		c.step("apply the saved plan", 1, "lan again", "apply", saved)
		want = nil
	}
	sent := h.scalesSince(writes)
	if tc.then == tc.stopped {
		// A request for the size the pool already has changes nothing.
		sent = slices.DeleteFunc(sent, func(body string) bool { return body == workersScale("workers", tc.then) })
	}
	if !slices.Equal(sent, want) {
		t.Errorf("the saved plan sent scales %v, want %v", sent, want)
	}
	h.landed, h.patched = nil, nil
	if !tc.finishes {
		c.step("a new plan", 0, "", "apply", "-auto-approve")
	}
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	destroyUnreferenced(c)
}

// TestAccStoppedScale_WithTwoPools checks that the provider skips both resizes
// if either pool's count no longer matches the plan or the expected progress of
// the earlier operation.
func TestAccStoppedScale_WithTwoPools(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	config := func(name string, cpu, gpu, storage int) string {
		return formatted(fmt.Sprintf(`
resource %q "test" {
  id                  = %q
  cluster_type        = "/v1/regions/%s/compute/cluster-types/mixed-cpu-gpu"
  storage_ceiling_gib = %d
  node_pool = {
    "cpu-workers" = { node_count = %d }
    "gpu-workers" = { node_count = %d }
  }
}
`, clusterType, name, accRegion, storage, cpu, gpu))
	}
	for _, tc := range []struct {
		name                       string
		stopped, cpu, gpu, gpuElse int
		storage                    int
		want                       []string
	}{
		{"both grow on", 2, 3, 4, 0, 200, []string{`{"nodePools":[{"id":"cpu-workers","nodeCount":3},{"id":"gpu-workers","nodeCount":4}]}`}},
		{"one grows and one shrinks", 2, 3, 1, 0, 200, []string{workersScale("cpu-workers", 3), workersScale("gpu-workers", 1)}},
		{"one lands past its size", 4, 3, 4, 0, 200, nil},
		{"somebody takes the other past", 2, 3, 4, 6, 200, nil},
		{"somebody shrinks the other past", 2, 3, 2, 1, 200, nil},
		// The request includes both pools, but one reaches its target size while the
		// request waits.
		{"one keeps its size", 2, 2, 4, 0, 100, []string{workersScale("gpu-workers", 4)}},
		{"one stays and theirs goes past", 2, 2, 4, 6, 100, nil},
	} {
		for _, reads := range []int{0, 2, 12} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, reads), func(t *testing.T) {
				t.Parallel()
				name := fmt.Sprintf("stoppools-%s-%d", strings.ReplaceAll(tc.name, " ", "-"), reads)
				path := clusterAPIPath(name)
				c := newCLIRun(t)
				h := holdOperation(t, c, name, false, scaleRequest)
				c.write(config(name, 1, 3, 100))
				c.must("apply", "-auto-approve")
				h.stop(t, c, config(name, tc.stopped, 3, 100), syscall.SIGTERM)
				c.write(config(name, tc.cpu, tc.gpu, tc.storage))
				saved := filepath.Join(c.dir, "saved")
				c.must("plan", "-out="+saved)
				theirs := func() {
					if tc.gpuElse != 0 {
						scaleOutside(t, path, "gpu-workers", tc.gpuElse)
					}
				}
				h.settlesAfter(reads)
				if reads == 0 {
					untilState(t, path, "active")
					theirs()
				} else {
					h.landed = theirs
				}
				writes := len(h.sent)
				if tc.want != nil {
					c.step("apply the saved plan", 0, "", "apply", saved)
				} else {
					c.step("apply the saved plan", 1, "lan again", "apply", saved)
				}
				if sent := h.scalesSince(writes); !slices.Equal(sent, tc.want) {
					t.Errorf("the saved plan sent scales %v, want %v", sent, tc.want)
				}
				h.landed = nil
				c.step("a new plan", 0, "", "apply", "-auto-approve")
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				c.destroysCleanly(name)
			})
		}
	}
}

// TestAccStoppedScale_ThenAnotherPoolInTheConfiguration adds or removes a pool
// from `node_pool` while another is still resizing after an interrupted apply.
// The next apply must finish both changes.
func TestAccStoppedScale_ThenAnotherPoolInTheConfiguration(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	config := func(name string, storage int, pools string) string {
		return formatted(fmt.Sprintf(`
resource %q "test" {
  id                  = %q
  cluster_type        = "/v1/regions/%s/compute/cluster-types/mixed-cpu-gpu"
  storage_ceiling_gib = %d
  node_pool = {%s}
}
`, clusterType, name, accRegion, storage, pools))
	}
	pool := func(id string, size int) string { return fmt.Sprintf("\n    %q = { node_count = %d }\n  ", id, size) }
	both := workersScale("cpu-workers", 3)[:len(workersScale("cpu-workers", 3))-2] + `,{"id":"gpu-workers","nodeCount":5}]}`
	for _, tc := range []struct {
		name, before, stopped, then string
		theirs                      int
		want                        []string
	}{
		{"joins", pool("cpu-workers", 1), pool("cpu-workers", 2), pool("cpu-workers", 3) + pool("gpu-workers", 5), 0, []string{both}},
		{"joins and somebody scaled it", pool("cpu-workers", 1), pool("cpu-workers", 2), pool("cpu-workers", 3) + pool("gpu-workers", 5), 2, nil},
		{"leaves", pool("cpu-workers", 1) + pool("gpu-workers", 2), pool("cpu-workers", 2) + pool("gpu-workers", 2), pool("gpu-workers", 3), 0,
			[]string{workersScale("gpu-workers", 3)}},
	} {
		for _, storage := range []int{100, 200} {
			for _, reads := range []int{0, 2, 12} {
				t.Run(fmt.Sprintf("%s/storage %d/%d", tc.name, storage, reads), func(t *testing.T) {
					t.Parallel()
					name := fmt.Sprintf("stopjoin-%s-%d-%d", strings.ReplaceAll(tc.name, " ", "-"), storage, reads)
					c := newCLIRun(t)
					t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
					c.addEnv(provider.EnvVar("API_VERSION"), "1.3.2") // An earlier one can't grow a pool from zero.
					h := holdOperation(t, c, name, false, scaleRequest)
					c.write(config(name, 100, tc.before))
					c.must("apply", "-auto-approve")
					h.stop(t, c, config(name, 100, tc.stopped), syscall.SIGTERM)
					c.write(config(name, storage, tc.then))
					saved := filepath.Join(c.dir, "saved")
					c.must("plan", "-out="+saved)
					theirs := func() {
						if tc.theirs != 0 {
							scaleOutside(t, h.path, "gpu-workers", tc.theirs)
						}
					}
					h.settlesAfter(reads)
					if reads == 0 {
						untilState(t, h.path, "active")
						theirs()
					} else {
						h.landed = theirs
					}
					writes := len(h.sent)
					if tc.theirs != 0 {
						c.step("apply the saved plan", 1, "lan again", "apply", saved)
					} else {
						c.step("apply the saved plan", 0, "", "apply", saved)
					}
					if sent := h.scalesSince(writes); !slices.Equal(sent, tc.want) {
						t.Errorf("the apply sent scales %v, want %v", sent, tc.want)
					}
					h.landed = nil
					c.step("a new plan", 0, "", "apply", "-auto-approve")
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
					c.destroysCleanly(name)
				})
			}
		}
	}
}

// TestAccStoppedScale_ThenAnotherSize changes the configured size after apply
// stops but before the platform finishes resizing.
func TestAccStoppedScale_ThenAnotherSize(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for _, tc := range []struct {
		name                string
		from, stopped, then int
		refused             bool
	}{
		{"more", 2, 3, 4, false},
		{"fewer", 6, 4, 3, false},
		{"back past it", 2, 5, 3, true},
	} {
		for _, reads := range []int{0, 5} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, reads), func(t *testing.T) {
				t.Parallel()
				name := fmt.Sprintf("stopscale-%s-%d", strings.ReplaceAll(tc.name, " ", "-"), reads)
				c := newCLIRun(t)
				h := holdOperation(t, c, name, false, scaleRequest)
				c.write(inferenceConfig(name, 4, tc.from))
				c.must("apply", "-auto-approve")
				h.stop(t, c, inferenceConfig(name, 4, tc.stopped), syscall.SIGTERM)
				c.write(inferenceConfig(name, 4, tc.then))
				saved := filepath.Join(c.dir, "saved")
				c.must("plan", "-out="+saved)
				h.settlesAfter(reads)
				if tc.refused {
					c.step("apply the saved plan", 1, "lan again", "apply", saved)
				} else {
					c.step("apply the saved plan", 0, "", "apply", saved)
				}
				c.step("apply", 0, "", "apply", "-auto-approve")
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				c.destroysCleanly(name)
			})
		}
	}
}
