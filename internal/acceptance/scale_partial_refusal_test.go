package acceptance

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
)

func TestAccCluster_ScaleRecordsProgressBeforeRefusal(t *testing.T) {
	fakeOnly(t, "it refuses the second scale request at the fake endpoint")
	t.Parallel()
	f := emptyPoolFixtureFor(t, "acc-scale-partial-refusal")
	const cpu, gpu = "cpu-workers", "gpu-workers"
	f.others[cpu] = 2
	f.write(1)
	attempts := refuseSecondScale(t, f)
	f.cli.destroyOnCleanup()
	f.cli.must("apply", "-auto-approve")

	f.others[cpu] = 1
	want := f.write(2)
	out, code := f.cli.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("the second scale exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "failed apply", out, "Could not scale the cluster", "fixture refused the second scale")
	partial := map[string]int{cpu: 2, gpu: 2}
	platformPoolsAre(t, f.path, partial)
	if got := storedScaleCounts(t, f.cli); !maps.Equal(got, partial) {
		t.Errorf("counts saved before refresh = %v, want %v", got, partial)
	}
	if !slices.Equal(attempts(), []string{gpu, cpu}) {
		t.Fatalf("scale attempts after refusal = %v, want [%s %s]", attempts(), gpu, cpu)
	}

	f.cli.must("apply", "-auto-approve")
	if !slices.Equal(attempts(), []string{gpu, cpu, cpu}) {
		t.Errorf("scale attempts after retry = %v, want [%s %s %s]", attempts(), gpu, cpu, cpu)
	}
	platformPoolsAre(t, f.path, want)
	requireNoChanges(t, f.cli, "retrying the missing scale")
}

func refuseSecondScale(t *testing.T, f emptyPoolCase) func() []string {
	t.Helper()
	var mu sync.Mutex
	var attempts []string
	proxyClusterRequests(t, f.cli, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path != f.path+"/scale" {
			return false
		}
		var scale struct {
			Pools []struct{ ID string } `json:"nodePools"`
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read scale request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err := json.Unmarshal(body, &scale); err != nil || len(scale.Pools) != 1 {
			t.Errorf("expected one pool in this scale: %+v, %v", scale, err)
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, scale.Pools[0].ID)
		if len(attempts) != 2 {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		writeAcceptanceFixture(t, w, map[string]any{"error": map[string]any{
			"code": 422, "reason": "INVALID_ARGUMENT", "message": "fixture refused the second scale",
		}})
		return true
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(attempts)
	}
}

func storedScaleCounts(t *testing.T, c *cliRun) map[string]int {
	t.Helper()
	var state struct {
		Resources []struct {
			Instances []struct {
				Attributes struct {
					Pools map[string]struct {
						Count int `json:"node_count"`
					} `json:"node_pool"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Resources) != 1 || len(state.Resources[0].Instances) != 1 {
		t.Fatal("expected one cluster in state")
	}
	counts := map[string]int{}
	for id, pool := range state.Resources[0].Instances[0].Attributes.Pools {
		counts[id] = pool.Count
	}
	return counts
}
