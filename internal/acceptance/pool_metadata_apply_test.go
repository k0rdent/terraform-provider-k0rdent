package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// poolRun runs Terraform against a lifecycle trace's proxy and reports the
// writes each command sends.
type poolRun struct {
	t    *testing.T
	tr   *lifecycleTrace
	name string
}

func newPoolRun(t *testing.T, name string) *poolRun {
	t.Helper()
	return &poolRun{t: t, tr: newLifecycleTrace(t, name), name: name}
}

func (p *poolRun) config(hcl string) {
	p.t.Helper()
	p.tr.c.write(formatHCL(hcl))
}

// command runs terraform and returns its exit code, what it printed, and the
// writes it sent.
func (p *poolRun) command(args ...string) (code int, out string, writes []string) {
	p.t.Helper()
	p.tr.mu.Lock()
	p.tr.requests = nil
	p.tr.mu.Unlock()
	out, code = p.tr.c.runCode(args...)
	p.tr.mu.Lock()
	defer p.tr.mu.Unlock()
	for _, line := range p.tr.requests {
		if method, _, _ := strings.Cut(line, " "); method == http.MethodPost || method == http.MethodPatch || method == http.MethodDelete {
			writes = append(writes, line)
		}
	}
	return code, out, writes
}

func (p *poolRun) must(args ...string) []string {
	p.t.Helper()
	code, out, writes := p.command(args...)
	if code != 0 {
		p.t.Fatalf("terraform %v exited %d:\n%s", args, code, out)
	}
	return writes
}

func (p *poolRun) labels(pool string) map[string]string {
	p.t.Helper()
	pools, err := platformPools(p.name)
	if err != nil {
		p.t.Fatal(err)
	}
	return pools[pool].Labels
}

func (p *poolRun) expectLabels(when, pool string, want map[string]string) {
	p.t.Helper()
	if got := p.labels(pool); !maps.Equal(got, want) {
		p.t.Errorf("%s: the platform's %s labels are %v, want %v", when, pool, got, want)
	}
}

func sentPoolMetadata(writes []string) []string {
	var out []string
	for _, w := range writes {
		if strings.HasPrefix(w, http.MethodPatch) && strings.Contains(w, `"nodePools"`) {
			out = append(out, w)
		}
	}
	return out
}

func workersLabelsConfig(name, labels string, workers int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool = {
    "workers" = { node_count = %d, labels = %s }
  }
}
`, clusterType, name, inferenceVersion(1), workers, labels)
}

// A saved plan writes the pool sets it planned, against the sets its prior
// state recorded. A scale-only plan sends no labels, even when another client
// changed them after the plan. A planned label change refuses a set another
// client changed after the plan, before sending it, and sends nothing for a
// set already at the planned value.
func TestAccCluster_SavedPlanPoolMetadataBase(t *testing.T) {
	fakeOnly(t, "it changes a pool's labels through the fake between plan and apply")
	t.Parallel()
	const name = "acc-saved-pool-base"
	p := newPoolRun(t, name)
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	p.config(workersLabelsConfig(name, `{ role = "declared" }`, 2))
	p.must("apply", "-auto-approve")

	elsewhere := map[string]string{"role": "external", "claimed": "yes"}
	p.config(workersLabelsConfig(name, `{ role = "declared" }`, 3))
	p.must("plan", "-out=scale.tfplan")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"external","claimed":"yes"}}]}`); err != nil {
		t.Fatal(err)
	}
	writes := p.must("apply", "scale.tfplan")
	if sent := sentPoolMetadata(writes); len(sent) != 0 {
		t.Errorf("the scale-only saved plan sent labels: %v", sent)
	}
	p.expectLabels("after the scale-only saved plan", "workers", elsewhere)

	p.config(workersLabelsConfig(name, `{ role = "next" }`, 3))
	p.must("plan", "-out=labels.tfplan")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"other"}}]}`); err != nil {
		t.Fatal(err)
	}
	code, out, writes := p.command("apply", "labels.tfplan")
	if code == 0 || !regexp.MustCompile(`labels or taints changed after the plan`).MatchString(out) {
		t.Errorf("a saved label change over another client's change exited %d:\n%s", code, out)
	}
	if sent := sentPoolMetadata(writes); len(sent) != 0 {
		t.Errorf("the refused saved plan sent labels: %v", sent)
	}
	p.expectLabels("after the refused saved plan", "workers", map[string]string{"role": "other"})

	p.must("plan", "-out=labels.tfplan")
	if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"workers","labels":{"role":"next"}}]}`); err != nil {
		t.Fatal(err)
	}
	if sent := sentPoolMetadata(p.must("apply", "labels.tfplan")); len(sent) != 0 {
		t.Errorf("a saved label change already in place sent labels: %v", sent)
	}
	p.expectLabels("after the saved plan already in place", "workers", map[string]string{"role": "next"})
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the plan after the saved plans exited %d:\n%s", code, out)
	}
}

// Changing labels together with `on_destroy_busy` while a kept create is
// still running doesn't take the provider-settings-only path: the apply
// waits for the create and sends nothing while it runs, the next plan still
// shows the labels, and the apply after the create finishes writes them.
func TestAccCluster_PoolLabelsWithDestroyBehaviorDuringCreate(t *testing.T) {
	fakeOnly(t, "it keeps a slow create through the fake")
	t.Parallel()
	const name = "acc-pool-labels-kept-create"
	p := newPoolRun(t, name)
	t.Cleanup(func() { p.command("destroy", "-auto-approve") })
	config := func(labels, extra, create string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id                = %q
  cluster_type      = %q
  display_name      = %q
  on_create_timeout = "keep"
  %s
  node_pool = {
    "workers" = { node_count = 2, labels = %s }
  }
  timeouts {
    create = %q
  }
}
`, clusterType, name, inferenceVersion(1), createsSlowly, extra, labels, create)
	}
	p.config(config(`{ role = "old" }`, "", "1s"))
	p.must("apply", "-auto-approve")
	p.config(config(`{ role = "new" }`, `on_destroy_busy = "wait"`, "1s"))
	code, out, writes := p.command("apply", "-auto-approve")
	if code == 0 || len(writes) != 0 {
		t.Errorf("the change while the create runs exited %d and sent %v, want a failure that sends nothing:\n%s", code, writes, out)
	}
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 2 || !strings.Contains(out, `"role" = "old" -> "new"`) {
		t.Errorf("the plan after the change exited %d, want the label change still planned:\n%s", code, out)
	}
	p.config(config(`{ role = "new" }`, `on_destroy_busy = "wait"`, "5m"))
	writes = p.must("apply", "-auto-approve")
	if sent := sentPoolMetadata(writes); len(sent) != 1 {
		t.Errorf("the apply after the create sent %d label writes, want 1: %v", len(sent), writes)
	}
	p.expectLabels("after the change", "workers", map[string]string{"role": "new"})
	if code, out, _ := p.command("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the final plan exited %d:\n%s", code, out)
	}
}

// failRollback rewrites each active read of name after an accepted PATCH to
// the failed cluster the contract describes when the previous sets couldn't
// be confirmed back in place.
func failRollback(name string) func(*http.Response) error {
	var accepted bool
	return func(resp *http.Response) error {
		if resp.Request.URL.Path != clusterAPIPath(name) {
			return nil
		}
		if resp.Request.Method == http.MethodPatch && resp.StatusCode == http.StatusAccepted {
			accepted = true
			return nil
		}
		if !accepted || resp.Request.Method != http.MethodGet || resp.StatusCode != http.StatusOK {
			return nil
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		var c map[string]any
		if err = json.Unmarshal(raw, &c); err != nil {
			return err
		}
		if c["state"] == "active" {
			c["state"], c["stateReason"], c["stateMessage"] = "failed", "INVALID_CONFIGURATION", "The previous labels could not be confirmed"
			if op, ok := c["operation"].(map[string]any); ok {
				op["status"], op["reason"] = "failed", "INVALID_CONFIGURATION"
			}
			if raw, err = json.Marshal(c); err != nil {
				return err
			}
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		resp.Header.Del("Content-Length")
		return nil
	}
}

// A label change that settles `failed`, its previous sets unconfirmed,
// fails the apply and records the failed cluster and the sets it reports,
// not the active cluster from before the write.
func TestAccCluster_PoolLabelsUnconfirmedRollbackRecorded(t *testing.T) {
	fakeOnly(t, "it rewrites the fake's answers after a label change")
	t.Parallel()
	const name = "acc-pool-labels-unconfirmed"
	p := newPoolRun(t, name)
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.command("destroy", "-auto-approve")
	})
	config := func(labels string) string {
		return workersLabelsConfig(name, labels, 2) + "\n"
	}
	p.config(config(`{ role = "old" }`))
	p.must("apply", "-auto-approve")
	p.tr.setEdit(failRollback(name))
	p.config(strings.Replace(config(`{ role = "new" }`), "node_pool", "timeouts {\n    update = \"8s\"\n  }\n  node_pool", 1))
	if code, out, _ := p.command("apply", "-auto-approve"); code == 0 {
		t.Fatalf("the failed label change exited 0:\n%s", out)
	}
	state, labels := p.recorded("workers")
	if state != "failed" || !maps.Equal(labels, map[string]string{"role": "new"}) {
		t.Errorf("state after the failed change records a %s cluster with labels %v, want failed and role=new", state, labels)
	}
}

// recorded is the cluster's state and one pool's labels as Terraform state holds them.
func (p *poolRun) recorded(pool string) (state string, labels map[string]string) {
	p.t.Helper()
	var shown struct {
		Values struct {
			RootModule struct {
				Resources []struct {
					Address string
					Values  struct {
						State    string                                        `json:"state"`
						NodePool map[string]struct{ Labels map[string]string } `json:"node_pool"`
					}
				}
			} `json:"root_module"`
		}
	}
	if err := json.Unmarshal([]byte(p.tr.c.must("show", "-json")), &shown); err != nil {
		p.t.Fatal(err)
	}
	for _, r := range shown.Values.RootModule.Resources {
		if r.Address == clusterAddr {
			return r.Values.State, r.Values.NodePool[pool].Labels
		}
	}
	p.t.Fatalf("state has no %s", clusterAddr)
	return "", nil
}

// Labels or taints for a pool that a ClusterType upgrade adds are refused
// at plan: the upgrade can't carry them, so the pool's first nodes would
// join without them. The upgrade alone applies, and a later apply that
// manages the pool sets them.
func TestAccCluster_PoolMetadataOnPoolTheUpgradeAdds(t *testing.T) {
	fakeOnly(t, "it uses a fake type whose second version adds a pool")
	t.Parallel()
	const name = "acc-pool-metadata-upgrade-adds"
	later := func(system string) string {
		return formatHCL(strings.Replace(poolConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 2), 2),
			"node_pool = {", "node_pool = {\n    system = { "+system+" }", 1))
	}
	labelled := later(`node_count = 1, labels = { role = "system" }`)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: formatHCL(poolConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 1), 2))},
			{Config: labelled, PlanOnly: true, ExpectError: regexp.MustCompile(`Labels and taints can't be set on a pool the upgrade\s+adds`)},
			{Config: formatHCL(poolConfig(name, boundsVersion("gpu-poolgrow", "eeeeeeee", 2), 2))},
			{
				Config:           labelled,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: inPlace().PreApply, PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh},
				Check:            platformPoolIs(name, "system", map[string]string{"role": "system"}),
			},
		},
	})
}

// Replacing the cluster with one of another ClusterType checks the pool sets
// against the new ClusterType, as its create does. Here the old type's
// control-plane pool is a worker pool on the new type, so its labels are
// valid.
func TestAccCluster_PoolMetadataReplacementChecksTheNewClusterType(t *testing.T) {
	t.Parallel()
	c, api, orphans, _ := newCatalogRun(t)
	catalog := "/v1/regions/" + accRegion + "/compute/cluster-types"
	if err := postFakeWith(api, catalog, `{"id":"roles-swapped","networkSchema":{},"displayName":"Roles swapped",
		"k8s":{"k0sVersion":"v1.35.0"},"nodePools":[
		{"id":"control-plane","role":"worker","displayName":"Workers","nodeCountDefault":1},
		{"id":"primary","role":"control-plane","displayName":"Control plane","nodeCountDefault":1}
	]}`); err != nil {
		t.Fatal(err)
	}
	swapped := catalog + "/roles-swapped"
	keepCatalogFixture(t, api, orphans, swapped)
	const name = "acc-pool-metadata-replacement"
	t.Cleanup(func() { c.runCode("destroy", "-auto-approve") })
	c.write(formatHCL(poolConfig(name, inferenceVersion(1), 1)))
	c.must("apply", "-auto-approve")
	c.write(formatHCL(fmt.Sprintf(`
resource %q "test" {
  id            = %q
  cluster_type  = %q
  allow_replace = true
  node_pool = {
    "control-plane" = { node_count = 1, labels = { role = "batch" } }
    "primary"       = { node_count = 1 }
  }
}
`, clusterType, name, swapped)))
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 2 {
		t.Fatalf("the replacement plan exited %d, want 2:\n%s", code, out)
	}
	c.must("apply", "-auto-approve")
	status, body, err := api.readContext(t.Context(), clusterAPIPath(name))
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), `"labels":{"role":"batch"}`) {
		t.Errorf("the replacement's pool labels: HTTP %d, %v\n%s", status, err, body)
	}
}

// A ClusterType without Kubernetes configuration takes no pool labels or
// taints, which plan refuses.
func TestAccCluster_PoolMetadataNeedsKubernetesClusterType(t *testing.T) {
	fakeOnly(t, "it uses a fake type without Kubernetes configuration")
	t.Parallel()
	const name = "acc-pool-metadata-bmaas"
	config := formatHCL(strings.Replace(poolConfig(name, boundsVersion("gpu-chain", "dddddddd", 4), 1),
		"node_count = 1 }", `node_count = 1, labels = { role = "batch" } }`, 1))
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: config, PlanOnly: true, ExpectError: regexp.MustCompile(`Labels and taints need a Kubernetes ClusterType`)},
		},
	})
}

// A null label value is refused at plan, not by a conversion error at apply.
func TestAccCluster_PoolLabelValueNull(t *testing.T) {
	fakeOnly(t, "it plans against the fake")
	t.Parallel()
	config := poolMetadataConfig("acc-pool-label-null", "acceptance", map[string]string{"cpu-workers": `node_count = 1, labels = { role = null }`})
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: config, PlanOnly: true, ExpectError: regexp.MustCompile(`Null node label value`)},
		},
	})
}

// A pool whose current taints carry a key reserved on its machines, from a
// ClusterType stored before such keys were refused, can't take a labels-only
// change: the platform refuses an update that keeps those taints. Plan says
// which field to set, and replacing the taints too applies.
func TestAccCluster_PoolMetadataKeptReservedKey(t *testing.T) {
	fakeOnly(t, "it uses the fake's legacy reserved taint marker")
	t.Parallel()
	const name, display = "acc-pool-metadata-reserved", "fake-legacy-reserved-taint"
	config := func(pool string) string {
		return poolMetadataConfig(name, display, map[string]string{"cpu-workers": pool})
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: config(`node_count = 1`)},
			{
				Config:      config(`node_count = 1, labels = { role = "batch" }`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)The pool keeps a reserved key.*node.kubernetes.io/not-ready.*leaves out\s+` + "`taints`"),
			},
			{
				Config:           config(`node_count = 1, labels = { role = "batch" }, taints = []`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: inPlace().PreApply, PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh},
				Check:            platformPoolIs(name, "cpu-workers", map[string]string{"role": "batch"}),
			},
		},
	})
}
