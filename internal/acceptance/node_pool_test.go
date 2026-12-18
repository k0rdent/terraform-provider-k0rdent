package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// Leaving `node_pool` out reads every pool the platform created into state,
// and the next plan has to accept that rather than propose an update.
func TestAccCluster_WithoutNodePoolPlansEmpty(t *testing.T) {
	fakeOnly(t, "it checks the pools and node count of the fake's cluster type")
	t.Parallel()
	const name = "acc-no-pool"
	config := fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
}
`, clusterType, name, clusterTypeRef)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".node_count", "2"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.control-plane.node_count", "1"),
					recordTestCheckResourceAttr(clusterAddr, "node_count", "3"),
				),
			},
			{Config: config, PlanOnly: true},
			{RefreshState: true},
			{Config: config, PlanOnly: true},
		},
	})
}

func TestAccCluster_EmptyPoolScaleWarnsAndRefusesBeforeWrite(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	f := emptyPoolFixtureFor(t, "acc-scale-from-zero-guard")
	f.cli.addEnv("K0RDENT_API_VERSION", "v1.3.1-rc.4")
	f.write(0)
	appliesSaved(t, f.cli, "create", []string{"create"})
	uid := assertCreateOutcome(t, f.cli, f.name, "active", false)
	f.display = "change while growing"
	want := f.write(2)
	want[f.grow] = 0
	sentNothing := clusterWrites(t, f.path)
	trace := filepath.Join(f.cli.dir, "empty-pool-platform.log")
	f.cli.addEnv("TF_LOG_PROVIDER", "TRACE")
	f.cli.addEnv("TF_LOG_PATH", trace)
	assertEmptyPoolRefusal(t, f, func(step string) {
		sentNothing(step)
		if writes := tracedClusterWrites(t, trace, f.path); len(writes) != 0 {
			t.Fatalf("%s sent cluster writes: %v", step, writes)
		}
	})
	assertClusterInstance(t, f.cli, uid, "active", false)
	platformPoolsAre(t, f.path, want)
	f.others["cpu-workers"] = 2
	want = f.write(0)
	appliesSaved(t, f.cli, "grow the nonempty companion", []string{"update"})
	platformPoolsAre(t, f.path, want)
	destroyEmptyPoolFixture(t, f)
}

// A configured pool scaled behind Terraform's back is drift, and the plan has
// to say so.
func TestAccCluster_ConfiguredPoolDriftShows(t *testing.T) {
	t.Parallel()
	const name = "acc-pool-drift"
	start := poolStart(2)
	steps := []resource.TestStep{
		{Config: clusterConfig(name, start)},
		{
			PreConfig: func() {
				if err := scaleClusterOutOfBand(name, accWorkerPool, start+3); err != nil {
					t.Fatal(err)
				}
			},
			Config:             clusterConfig(name, start),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		},
		{
			Config: clusterConfig(name, start),
			Check:  recordTestCheckResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".node_count", strconv.Itoa(start)),
		},
	}
	if noReservations() {
		t.Log(noReservationsStep3)
		steps = steps[:2]
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps:                    steps,
	})
}

func TestScaleDriftWaitRequiresRequestedActiveCount(t *testing.T) {
	const stale = `{"state":"active","nodePools":[{"id":"workers","nodeCount":2}]}`
	const current = `{ "state" : "active", "nodePools" : [ { "id" : "workers", "nodeCount" : 5 } ] }`
	for _, tc := range []struct {
		name, first, later string
		wantReads          int
		wantErr            string
	}{
		{"stale count", stale, current, 2, ""},
		{"malformed read then requested count", `{`, current, 2, ""},
		{"malformed read then stale count", `{`, stale, 10, "unexpected end of JSON input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads int
			oldEndpoint, oldHTTP, oldReal := endpoint, harnessHTTP, realAPI
			endpoint, realAPI = "http://scale.invalid", false
			harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/regions/global/auth/token":
					if _, writeErr := w.Write([]byte(`{"access_token":"stand-in"}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compute/clusters/scale-me/scale"):
					if _, writeErr := w.Write([]byte(`{}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters/scale-me"):
					reads++
					body := tc.later
					if reads == 1 {
						body = tc.first
					}
					if _, writeErr := w.Write([]byte(body)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
				return w.Result(), nil
			})}
			t.Cleanup(func() { endpoint, harnessHTTP, realAPI = oldEndpoint, oldHTTP, oldReal })
			t.Setenv("K0RDENT_CLIENT_ID", "")
			t.Setenv("K0RDENT_CLIENT_SECRET", "")

			err := scaleClusterOutOfBand("scale-me", "workers", 5)
			if tc.wantErr == "" && err != nil {
				t.Errorf("after %d reads: %v", reads, err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("after %d reads: %v, want %q", reads, err, tc.wantErr)
			}
			if reads != tc.wantReads {
				t.Errorf("scale wait stopped after %d reads, want %d", reads, tc.wantReads)
			}
		})
	}
}

// scaleClusterOutOfBand scales through the API and waits for it to settle, so
// the next refresh reads the new count rather than one still in flight.
func scaleClusterOutOfBand(id, pool string, count int) error {
	token, err := mintFakeToken()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"nodePools": []map[string]any{{"id": pool, "nodeCount": count}},
	})
	if err != nil {
		return err
	}
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/" + id
	req, err := http.NewRequest(http.MethodPost, endpoint+path+"/scale", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the fake refused the scale: %s", resp.Status)
	}
	// The fake settles in a few reads. A real cluster settles in its own
	// time, so a real-API run waits for it, five minutes at most.
	tries, delay := 10, time.Duration(0)
	if realAPI {
		tries, delay = 100, 3*time.Second
	}
	var readErr error
	if testwait.Retry(context.Background(), tries, 0, func(_ int) (bool, time.Duration) {
		status, body, err := readFake(path)
		if err != nil {
			readErr = err
			return true, 0
		}
		if status != http.StatusOK {
			readErr = fmt.Errorf("read the scaled cluster: HTTP %d", status)
			return false, delay
		}
		var cluster pipelineCluster
		if err := json.Unmarshal(body, &cluster); err != nil {
			readErr = fmt.Errorf("read the scaled cluster: %w", err)
			return false, delay
		}
		if cluster.State == "active" && cluster.nodesIn(pool) == count {
			readErr = nil
			return true, 0
		}
		return false, delay
	}) {
		return readErr
	}
	if readErr != nil {
		return fmt.Errorf("%s did not settle after the scale: %w", id, readErr)
	}
	return fmt.Errorf("%s did not settle after the scale", id)
}
