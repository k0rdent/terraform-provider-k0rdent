package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// A cluster created with CPU nodes only gains its first GPU node and gives it
// back, each through a saved plan. Nothing tells the provider which API
// version it talks to, because no user should have to.
func TestAccCluster_GrowsAnEmptyPoolWithNothingSet(t *testing.T) {
	fakeOnly(t, "the pipeline test covers a real API")
	t.Parallel()
	f := emptyPoolFixtureFor(t, "acc-grow-empty-pool")
	recorder := newPipelineRecorder(t, endpoint)
	want := f.write(0)
	appliesSaved(t, f.cli, "create", []string{"create"})
	uid := assertCreateOutcome(t, f.cli, f.name, "active", false)
	platformPoolsAre(t, f.path, want)
	f.cli.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)

	for _, n := range []int{1, 0} {
		want = f.write(n)
		start := recorder.mark()
		plan := appliesSaved(t, f.cli, fmt.Sprintf("scale to %d", n), []string{"update"})
		if strings.Contains(strings.ReplaceAll(plan, "Warning: Provider development overrides are in effect", ""), "Warning:") {
			t.Errorf("the plan to %d nodes has a warning:\n%s", n, plan)
		}
		if writes := recorder.writesSince(start); len(writes) != 1 || !strings.Contains(fmt.Sprint(writes[0]), "/scale") {
			t.Errorf("scaling to %d nodes sent %v, want one scale request", n, writes)
		}
		assertClusterInstance(t, f.cli, uid, "active", false)
		platformPoolsAre(t, f.path, want)
	}
	destroyEmptyPoolFixture(t, f)
}

// An older platform can accept the scale of an empty pool and settle without
// the node. The apply has to fail and name the pool, and the next plan has to
// offer the growth again.
func TestAccCluster_GrowthThePlatformDropsFailsTheApply(t *testing.T) {
	fakeOnly(t, "it edits what the platform answers")
	t.Parallel()
	for name, omitted := range map[string]bool{"zero": false, "omitted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := emptyPoolFixtureFor(t, "acc-dropped-growth-"+name)
			recorder := newPipelineRecorder(t, endpoint)
			f.write(0)
			appliesSaved(t, f.cli, "create", []string{"create"})
			f.cli.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
			f.write(1)
			f.cli.must("plan", "-out=grow.tfplan")
			var scaled atomic.Bool
			recorder.setResponseEdit(func(resp *http.Response) error {
				if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == f.path+"/scale" {
					scaled.Store(true)
				}
				if !scaled.Load() {
					return nil
				}
				return dropPool(resp, f.path, f.grow, omitted)
			})
			out, code := f.cli.runCode("apply", "grow.tfplan")
			if code != 1 {
				t.Fatalf("the apply exited %d, want a failure:\n%s", code, out)
			}
			mustSay(t, "the apply", out, "The node pool didn't grow", f.grow, "API v1.3.2 or later")
			if strings.Contains(out, "inconsistent result") {
				t.Errorf("Terraform blames the provider for the platform's answer:\n%s", out)
			}
			if out, code := f.cli.runCode("plan", "-detailed-exitcode"); code != 2 || !strings.Contains(out, "~ node_count") {
				t.Errorf("the plan after it exited %d, want the growth again:\n%s", code, out)
			}
			recorder.setResponseEdit(nil)
			destroyEmptyPoolFixture(t, f)
		})
	}
}

// dropPool makes a read of the cluster at path report pool with no nodes, or
// leave it out.
func dropPool(resp *http.Response, path, pool string, omitted bool) error {
	if resp.Request.Method != http.MethodGet || resp.Request.URL.Path != path || resp.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if err = resp.Body.Close(); err != nil {
		return err
	}
	var body map[string]any
	if err = json.Unmarshal(raw, &body); err != nil {
		return err
	}
	pools, ok := body["nodePools"].([]any)
	if !ok {
		return fmt.Errorf("the cluster read has nodePools of type %T", body["nodePools"])
	}
	body["nodePools"] = slices.DeleteFunc(pools, func(p any) bool {
		held, ok := p.(map[string]any)
		if !ok || held["id"] != pool {
			return false
		}
		held["nodeCount"] = 0
		return omitted
	})
	if raw, err = json.Marshal(body); err != nil {
		return err
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	return nil
}
