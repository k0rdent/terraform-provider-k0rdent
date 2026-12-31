//go:build unix

package acceptance

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const earlyDeleteFailure = "EARLY_DELETE_FAIL"

// unreadable stands for a reading of the free servers that failed.
const unreadable = -1

// scriptedServers is a pool with these free counts, one for each reading. The
// last one stays.
func scriptedServers(t *testing.T, counts ...int64) *serverReturn {
	s := &serverReturn{settle: 40 * time.Millisecond, limit: 100 * time.Millisecond, pause: 20 * time.Millisecond}
	s.free = func(context.Context) ([]poolcapacity.Pool, error) {
		if p := s.cluster; p != nil && !p.confirmedGone {
			t.Errorf("the free servers were read while the cluster %s still existed", p.name)
		}
		count := counts[0]
		if len(counts) > 1 {
			counts = counts[1:]
		}
		if count == unreadable {
			return nil, errors.New("the metrics are down")
		}
		return []poolcapacity.Pool{{MachineType: "cpu", Free: count, Required: 3}}, nil
	}
	return s
}

// earlyDeleteFailures lists what the pool shows. fails lists the checks expected
// to fail. Every other check must pass.
var earlyDeleteFailures = map[string]struct {
	counts      []int64
	broken      map[string]func(*pipelineRun)
	fails, says []string
	creates     bool // a check got as far as a create
	whole       bool // the pool is a reservation of three servers
}{
	"first-server-stays-out": {
		counts: []int64{3, 2},
		fails:  []string{testmatrix.EarlyDeleteOwn, testmatrix.EarlyDeleteLostCreate},
		says: []string{"the delete of ", "acc-pipeline-own-", "Free before the create: 3 of cpu. Free after the delete: 2 of cpu.",
			"can't tell whose servers are missing", "not started, an earlier check's server didn't come back"},
		creates: true,
	},
	"second-server-stays-out": {
		counts:  []int64{3, 3, 3, 2},
		fails:   []string{testmatrix.EarlyDeleteLostCreate},
		says:    []string{"acc-pipeline-lost-", "Free before the create: 3 of cpu. Free after the delete: 2 of cpu."},
		creates: true,
	},
	"unreadable-before": {
		counts: []int64{unreadable},
		fails:  []string{testmatrix.EarlyDeleteOwn, testmatrix.EarlyDeleteLostCreate},
		says: []string{"the free servers can't be read before the create: the metrics are down",
			"not started, the free servers couldn't be read"},
	},
	"earlier-server-stays-out": {
		counts: []int64{2},
		fails:  []string{testmatrix.EarlyDeleteOwn, testmatrix.EarlyDeleteLostCreate},
		says: []string{"reserved servers are still missing before the create. Free: 2 of cpu",
			"not started, not all reserved servers came back from earlier work"},
		whole: true,
	},
	"unreadable-after": {
		counts: []int64{3, unreadable},
		fails:  []string{testmatrix.EarlyDeleteOwn, testmatrix.EarlyDeleteLostCreate},
		says: []string{"the free servers can't be read after the delete of ", "the metrics are down",
			"Free before the create: 3 of cpu. Free after the delete: unknown.", "can't tell whose servers are missing"},
		creates: true,
	},
	"cluster-stays": {
		counts: []int64{3},
		broken: map[string]func(*pipelineRun){testmatrix.EarlyDeleteOwn: func(p *pipelineRun) {
			p.seed(p.token)
			p.recorder.interceptWrite(p.t, http.MethodDelete, p.path, http.StatusForbidden)
			p.t.Fatal("failed on purpose")
		}},
		fails: []string{testmatrix.EarlyDeleteOwn, testmatrix.EarlyDeleteLostCreate},
		says: []string{"failed on purpose", "cleanup didn't remove acc-pipeline-own-",
			"not started, the cluster acc-pipeline-own-", "wasn't confirmed gone, so its server may still be in use"},
		creates: true,
	},
	// The server came back, so the next check can have its turn.
	"failed-check": {
		counts:  []int64{3},
		broken:  map[string]func(*pipelineRun){testmatrix.EarlyDeleteOwn: func(p *pipelineRun) { p.t.Fatal("failed on purpose") }},
		fails:   []string{testmatrix.EarlyDeleteOwn},
		says:    []string{"failed on purpose"},
		creates: true,
	},
}

func TestAccEarlyDeletes_StopAtTheFirstMissingServer(t *testing.T) {
	fakeOnly(t, "it scripts the free servers")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	if name := os.Getenv(earlyDeleteFailure); name != "" {
		failure := earlyDeleteFailures[name]
		servers := scriptedServers(t, failure.counts...)
		servers.whole = failure.whole
		runEarlyDeletes(t, servers, failure.broken)
		return
	}
	t.Parallel()
	for name, failure := range earlyDeleteFailures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const test = "TestAccEarlyDeletes_StopAtTheFirstMissingServer"
			out := runBrokenChild(t, test, []string{earlyDeleteFailure + "=" + name, testmatrix.OtherCLIsEnv + "="})
			requireOnlyFailures(t, out, test+"/", subtestNames(testmatrix.PipelineEarlyDeleteTest, testmatrix.EarlyDeleteChecks(nil)), failure.fails)
			for _, want := range failure.says {
				if !strings.Contains(out, want) {
					t.Errorf("the output doesn't say %q", want)
				}
			}
			if strings.Contains(out, "still existed") {
				t.Error("a count was read at the wrong time")
			}
			if created := strings.Contains(out, "API POST "+clusterCollection); created != failure.creates {
				t.Errorf("a cluster was created = %t, want %t", created, failure.creates)
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
}

func TestAccEarlyDeletes_PassOnceEveryServerIsBack(t *testing.T) {
	fakeOnly(t, "it scripts the free servers")
	t.Parallel()
	// Each check reads 3 before its create. The first server is back at once, the
	// second after two more readings.
	servers := scriptedServers(t, 3, 3, 3, 2, unreadable, 3)
	runEarlyDeletes(t, servers, nil)
	if servers.lost != "" {
		t.Errorf("the checks stopped: %s", servers.lost)
	}
}

func TestServerReturnComparesEachPoolAfterTheCountSettles(t *testing.T) {
	t.Parallel()
	pools := func(cpu, gpu int64) []poolcapacity.Pool {
		return []poolcapacity.Pool{{MachineType: "cpu", Free: cpu}, {MachineType: "gpu", Free: gpu}}
	}
	before := pools(3, 1)
	for _, tc := range []struct {
		name string
		at   func(time.Duration) ([]poolcapacity.Pool, error)
		want string
	}{
		{"back at once", func(time.Duration) ([]poolcapacity.Pool, error) { return pools(3, 1), nil }, ""},
		{"back late", func(d time.Duration) ([]poolcapacity.Pool, error) {
			if d < 20*time.Minute {
				return pools(2, 1), nil
			}
			return pools(3, 1), nil
		}, ""},
		{"readable late", func(d time.Duration) ([]poolcapacity.Pool, error) {
			if d < 20*time.Minute {
				return nil, errors.New("down")
			}
			return pools(3, 1), nil
		}, ""},
		// The first samples can be older than the create.
		{"an old sample", func(d time.Duration) ([]poolcapacity.Pool, error) {
			if d < poolcapacity.MaxAge {
				return pools(3, 1), nil
			}
			return pools(2, 1), nil
		}, "Free after the delete: 2 of cpu, 1 of gpu"},
		{"more in another pool", func(time.Duration) ([]poolcapacity.Pool, error) { return pools(2, 4), nil }, "Free after the delete: 2 of cpu, 4 of gpu"},
		{"the last reading fails", func(d time.Duration) ([]poolcapacity.Pool, error) {
			if d < 20*time.Minute {
				return pools(2, 1), nil
			}
			return nil, errors.New("down")
		}, "can't be read after the delete of the-cluster: down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				gone := time.Now()
				s := poolServers()
				s.free = func(context.Context) ([]poolcapacity.Pool, error) { return tc.at(time.Since(gone)) }
				err := s.await(t.Context(), before, "the-cluster")
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("got %v, want %q", err, tc.want)
				}
				if took := time.Since(gone); took > s.settle+s.limit {
					t.Errorf("waited %s, want at most %s", took, s.settle+s.limit)
				}
			})
		})
	}
}

// On real servers a run that names no pool can't tell whether they came back.
func TestPoolServersNeedTheirSettings(t *testing.T) {
	t.Setenv("REAL_API_CAPACITY_POOLS", "")
	if pools, err := readPoolServers(t.Context()); err == nil {
		t.Errorf("without its settings the reading is %v", pools)
	}
	was := realAPI
	t.Cleanup(func() { realAPI = was })
	for _, tc := range []struct{ real, reads bool }{{false, false}, {true, true}} {
		if realAPI = tc.real; (poolServers().free != nil) != tc.reads {
			t.Errorf("with a real API = %t, the servers are read = %t, want %t", tc.real, !tc.reads, tc.reads)
		}
	}
}

// A check that lost its reader must fail on real servers instead of passing.
func TestServerReturnNeedsAReaderOnHardware(t *testing.T) {
	const child = "K0RDENT_TEST_SERVER_RETURN_READER"
	if os.Getenv(child) != "" {
		setCleanupLandscape(t, true, "https://hardware.example", "")
		(&serverReturn{}).follow(t)
		return
	}
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "TF_ACC=", child+"=1")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "nothing reads the free servers") {
		t.Errorf("the check ended with %v, want a failure that names the missing reader:\n%s", err, out)
	}
}
