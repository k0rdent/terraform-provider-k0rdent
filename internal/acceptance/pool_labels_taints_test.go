package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

var mixedTypeRef = "/v1/regions/" + accRegion + "/compute/cluster-types/mixed-cpu-gpu"

// headVersionRef pins the fake's GPU training type to its head, version 3,
// and mixedVersionRef the mixed type to its only version.
// A create that names no version plans its pools' labels and effective_taints
// unknown, as it may bind to a later version, so a test of the sets a create
// plans from its catalog pins one.
var (
	headVersionRef  = clusterTypeRef + "/versions/33333333-3333-3333-3333-333333333333"
	mixedVersionRef = mixedTypeRef + "/versions/abababab-0000-4000-8000-000000000001"
)

// poolMetadataConfig is a cluster on the mixed CPU and GPU type with one
// `node_pool` line per pool, each written as HCL.
func poolMetadataConfig(name, display string, pools map[string]string) string {
	var lines strings.Builder
	for _, id := range slices.Sorted(maps.Keys(pools)) {
		fmt.Fprintf(&lines, "    %q = { %s }\n", id, pools[id])
	}
	return formatHCL(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    "control-plane" = { node_count = 1 }
%s  }
}
`, clusterType, name, mixedTypeRef, display, lines.String()))
}

// formatHCL is config as terraform fmt writes it, which the HCL fixture
// check holds every acceptance configuration to.
// platformPool is one pool's labels and taints as the fake reports them.
type platformPool struct {
	Labels map[string]string `json:"labels"`
	Taints []struct {
		Key    string  `json:"key"`
		Value  *string `json:"value"`
		Effect string  `json:"effect"`
	} `json:"taints"`
}

func (p platformPool) taints() []string {
	out := make([]string, 0, len(p.Taints))
	for _, t := range p.Taints {
		value := ""
		if t.Value != nil {
			value = "=" + *t.Value
		}
		out = append(out, t.Key+value+":"+t.Effect)
	}
	return out
}

func platformPools(name string) (map[string]platformPool, error) {
	status, body, err := readFake(clusterAPIPath(name))
	if err != nil || status != http.StatusOK {
		return nil, fmt.Errorf("reading %s: %d %v", name, status, err)
	}
	var c struct {
		NodePools []struct {
			ID string `json:"id"`
			platformPool
		} `json:"nodePools"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, err
	}
	out := map[string]platformPool{}
	for _, p := range c.NodePools {
		out[p.ID] = p.platformPool
	}
	return out, nil
}

// platformPoolIs checks the platform's set for one pool. A nil labels or
// taints means none.
func platformPoolIs(name, pool string, labels map[string]string, taints ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		pools, err := platformPools(name)
		if err != nil {
			return err
		}
		got := pools[pool]
		if !maps.Equal(got.Labels, labels) || !slices.Equal(got.taints(), taints) {
			return fmt.Errorf("the platform's pool %s has labels %v and taints %v, want %v and %v", pool, got.Labels, got.taints(), labels, taints)
		}
		return nil
	}
}

// poolPatches counts the PATCHes the provider sends a cluster from the
// moment the step's PreConfig starts it.
func poolPatches(name string, want int) (start func(*testing.T) func(), check resource.TestCheckFunc) {
	c := &requestCounter{method: http.MethodPatch, path: clusterAPIPath(name)}
	return c.start, func(*terraform.State) error {
		n, err := fakeServed(c.method, c.path)
		if err != nil {
			return err
		}
		if n-c.before != want {
			return fmt.Errorf("the provider sent %d PATCH %s, want %d", n-c.before, c.path, want)
		}
		return nil
	}
}

const (
	systemPool = `node_count = 1, labels = { role = "system" }, taints = [{ key = "dedicated", value = "system", effect = "NoSchedule" }]`
	// The startup taint has no value, and is written first, out of the
	// platform's order.
	gpuPool = `node_count = 1, labels = { role = "gpu", tier = "a" }, taints = [` +
		`{ key = "example.com/startup", effect = "NoSchedule" }, { key = "dedicated", value = "gpu", effect = "NoSchedule" }]`
)

func refreshedEmpty() resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
}

// Distinct pools at create, a change in place, one label and one taint
// removed, the arguments removed, and `{}` and `[]`. Removing `labels` leaves
// the labels, and removing written `taints` clears them. After each apply a
// refresh-only plan and a refreshed plan are empty.
func TestAccCluster_PoolLabelsAndTaints(t *testing.T) {
	fakeOnly(t, "it reads each pool's labels and taints back from the fake")
	t.Parallel()
	const name = "acc-pool-labels"
	config := func(cpu, gpu string) string {
		return poolMetadataConfig(name, "acceptance", map[string]string{"cpu-workers": cpu, "gpu-workers": gpu})
	}
	created := config(systemPool, gpuPool)
	// The CPU pool's taint loses its value in place: Terraform pairs list
	// elements by index, and the plan mustn't carry the old value over.
	platformPool := `node_count = 1, labels = { role = "platform" }, taints = [{ key = "dedicated", effect = "NoSchedule" }]`
	changed := config(platformPool, gpuPool)
	trimmed := config(platformPool,
		`node_count = 1, labels = { role = "gpu" }, taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }]`)
	unmanaged := config(`node_count = 1`,
		`node_count = 1, labels = { role = "gpu" }, taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }]`)
	cleared := config(`node_count = 1, labels = {}, taints = []`, `node_count = 1, labels = {}, taints = []`)
	startChanged, oneChange := poolPatches(name, 1)
	startUnmanaged, clearOnly := poolPatches(name, 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: created,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					// Everything the configuration writes is known at plan, a
					// left-out value included.
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectKnownValue(clusterAddr,
							tfjsonpath.New("node_pool").AtMapKey("gpu-workers").AtMapKey("taints").AtSliceIndex(0).AtMapKey("value"), knownvalue.Null()),
						// The written set, in the platform's order.
						plancheck.ExpectKnownValue(clusterAddr,
							tfjsonpath.New("node_pool").AtMapKey("gpu-workers").AtMapKey("effective_taints").AtSliceIndex(0).AtMapKey("key"),
							knownvalue.StringExact("dedicated")),
					},
					PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh,
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					platformPoolIs(name, "cpu-workers", map[string]string{"role": "system"}, "dedicated=system:NoSchedule"),
					platformPoolIs(name, "gpu-workers", map[string]string{"role": "gpu", "tier": "a"},
						"dedicated=gpu:NoSchedule", "example.com/startup:NoSchedule"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.gpu-workers.taints.0.key", "example.com/startup"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.gpu-workers.effective_taints.1.key", "example.com/startup"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.control-plane.labels"),
				),
			},
			{RefreshState: true, ExpectNonEmptyPlan: false},
			{Config: created, PlanOnly: true},
			{
				PreConfig: func() { startChanged(t)() },
				Config:    changed,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					// No count moves, so the cluster's total stays known at plan.
					PreApply: append(inPlace().PreApply,
						plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_count"), knownvalue.Int64Exact(3))),
					PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh,
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					oneChange,
					platformPoolIs(name, "cpu-workers", map[string]string{"role": "platform"}, "dedicated:NoSchedule"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.cpu-workers.taints.0.value"),
					platformPoolIs(name, "gpu-workers", map[string]string{"role": "gpu", "tier": "a"},
						"dedicated=gpu:NoSchedule", "example.com/startup:NoSchedule"),
				),
			},
			{
				Config:           trimmed,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: inPlace().PreApply, PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh},
				Check:            platformPoolIs(name, "gpu-workers", map[string]string{"role": "gpu"}, "dedicated=gpu:NoSchedule"),
			},
			{RefreshState: true},
			{
				// Removed from the configuration: the labels stay, and one
				// PATCH clears the written taints.
				PreConfig: func() { startUnmanaged(t)() },
				Config:    unmanaged,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(clusterAddr, plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey("cpu-workers").AtMapKey("taints"), knownvalue.Null()),
						plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey("cpu-workers").AtMapKey("effective_taints"), knownvalue.Null()),
					},
					PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh,
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					clearOnly,
					platformPoolIs(name, "cpu-workers", map[string]string{"role": "platform"}),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.cpu-workers.labels.role", "platform"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.cpu-workers.taints"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.cpu-workers.effective_taints"),
				),
			},
			{
				Config:           cleared,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: inPlace().PreApply, PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh},
				Check: resource.ComposeAggregateTestCheckFunc(
					platformPoolIs(name, "cpu-workers", nil),
					platformPoolIs(name, "gpu-workers", nil),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.cpu-workers.labels.%", "0"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.gpu-workers.taints.#", "0"),
				),
			},
			{RefreshState: true},
			{Config: cleared, PlanOnly: true},
		},
	})
}

// startPoolMetadataChange sets a pool's labels and taints as another client
// would. It returns the cluster as the platform answers it, `updating`,
// without waiting for the change to settle.
func startPoolMetadataChange(name, body string) ([]byte, error) {
	token, err := mintFakeToken()
	if err != nil {
		return nil, err
	}
	path := clusterAPIPath(name)
	req, err := http.NewRequest(http.MethodPatch, endpoint+path, bytes.NewBufferString(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	out, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusAccepted {
		return nil, fmt.Errorf("PATCH %s answered %d: %s %v", path, resp.StatusCode, out, err)
	}
	return out, nil
}

// changePoolMetadataOutOfBand sets a pool's labels and taints as another
// client would, and waits for the change to settle.
func changePoolMetadataOutOfBand(name, body string) error {
	if _, err := startPoolMetadataChange(name, body); err != nil {
		return err
	}
	path := clusterAPIPath(name)
	var state string
	testwait.Retry(context.Background(), 10, 0, func(int) (bool, time.Duration) {
		_, body, err := readFake(path)
		var c struct{ State string }
		if err == nil && json.Unmarshal(body, &c) == nil {
			state = c.State
		}
		return state == "active", 0
	})
	if state != "active" {
		return fmt.Errorf("%s did not settle after the change: %s", name, state)
	}
	return nil
}

// A configuration without the arguments sends no labels or taints: a create
// gets the ClusterType's, which `effective_taints` plans and reports while
// `taints` stays null, a set changed by another client shows no drift, and an
// apply that changes something else leaves that set alone.
func TestAccCluster_PoolMetadataLeftOutSendsNothing(t *testing.T) {
	fakeOnly(t, "it changes a pool's labels through the fake")
	t.Parallel()
	const name = "acc-pool-labels-unset"
	config := func(display string, workers int) string {
		return formatHCL(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    "control-plane" = { node_count = 1 }
    %q = { node_count = %d }
  }
}
`, clusterType, name, headVersionRef, display, accWorkerPool, workers))
	}
	elsewhere := map[string]string{"role": "batch"}
	startCreate, createPatches := poolPatches(name, 0)
	startRename, renamePatches := poolPatches(name, 1) // the display name, and nothing else
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				PreConfig: func() { startCreate(t)() },
				Config:    config("acceptance", 2),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey(accWorkerPool).AtMapKey("taints"), knownvalue.Null()),
						plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("node_pool").AtMapKey(accWorkerPool).AtMapKey("effective_taints"),
							knownvalue.ListSizeExact(2)),
					},
					PostApplyPostRefresh: refreshedEmpty().PostApplyPostRefresh,
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					createPatches,
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".taints"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".effective_taints.#", "2"),
					platformPoolIs(name, accWorkerPool, map[string]string{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"},
						"accelerator:NoExecute", "gpu=reserved:NoSchedule"),
				),
			},
			{
				PreConfig: func() {
					if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"`+accWorkerPool+`","labels":{"role":"batch"},"taints":[]}]}`); err != nil {
						t.Fatal(err)
					}
				},
				Config:   config("acceptance", 2),
				PlanOnly: true,
			},
			{
				PreConfig: func() { startRename(t)() },
				Config:    config("renamed", 3),
				Check: resource.ComposeAggregateTestCheckFunc(
					renamePatches,
					platformPoolIs(name, accWorkerPool, elsewhere),
					recordTestCheckResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".labels.role", "batch"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".taints"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool."+accWorkerPool+".effective_taints"),
				),
			},
		},
	})
}

// A configured set changed by another client is drift, and the next apply
// puts the configured set back.
func TestAccCluster_ConfiguredPoolMetadataDriftShows(t *testing.T) {
	fakeOnly(t, "it changes a pool's labels through the fake")
	t.Parallel()
	const name = "acc-pool-labels-drift"
	config := poolMetadataConfig(name, "acceptance", map[string]string{"cpu-workers": systemPool, "gpu-workers": "node_count = 1"})
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					if err := changePoolMetadataOutOfBand(name, `{"nodePools":[{"id":"cpu-workers","labels":{"role":"system","extra":"x"}}]}`); err != nil {
						t.Fatal(err)
					}
				},
				Config:             config,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: config,
				Check:  platformPoolIs(name, "cpu-workers", map[string]string{"role": "system"}, "dedicated=system:NoSchedule"),
			},
		},
	})
}

// The plan refuses labels on a pool the platform would refuse them on, and
// a change the platform doesn't apply fails the apply with the sets it kept.
func TestAccCluster_PoolMetadataRefusals(t *testing.T) {
	fakeOnly(t, "it uses the fake's failed node pool change")
	t.Parallel()
	const name = "acc-pool-labels-refused"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: formatHCL(strings.Replace(poolMetadataConfig(name, "fake-pool-metadata-fails", map[string]string{"cpu-workers": "node_count = 1"}),
					`"control-plane" = { node_count = 1 }`, `"control-plane" = { node_count = 1, labels = { role = "system" } }`, 1)),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Labels and taints need a worker pool`),
			},
			{Config: poolMetadataConfig(name, "fake-pool-metadata-fails", map[string]string{"cpu-workers": "node_count = 1"})},
			{
				Config:      poolMetadataConfig(name, "fake-pool-metadata-fails", map[string]string{"cpu-workers": systemPool}),
				ExpectError: regexp.MustCompile(`The platform kept the node pools' previous labels or taints`),
			},
			{
				Config:             poolMetadataConfig(name, "fake-pool-metadata-fails", map[string]string{"cpu-workers": systemPool}),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}
