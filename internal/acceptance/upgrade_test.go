package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// The fake's gpu-inference history: v1 and v2 available, v2 allowing at most
// four workers, v3 a draft, v4 available, and v5 available but failing to
// reconcile when upgraded into.
var inferenceRef = "/v1/regions/" + accRegion + "/compute/cluster-types/gpu-inference"

func inferenceVersion(n int) string {
	return fmt.Sprintf("%s/versions/aaaaaaaa-0000-4000-8000-%012d", inferenceRef, n)
}

func inferenceConfig(name string, version, workers int) string {
	return poolConfig(name, inferenceVersion(version), workers)
}

func poolConfig(name, ref string, workers int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool = {
    "workers" = { node_count = %d }
  }
}
`, clusterType, name, ref, workers)
}

// boundsVersion spells version n of one of the fake's bounds types.
func boundsVersion(typeID, prefix string, n int) string {
	return fmt.Sprintf("/v1/regions/"+accRegion+"/compute/cluster-types/%s/versions/%s-0000-4000-8000-%012d",
		typeID, prefix, n)
}

func inPlace() resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(clusterAddr, plancheck.ResourceActionUpdate),
	}}
}

func TestAccCluster_UpgradeKeepsNodePoolLabelsAndTaints(t *testing.T) {
	fakeOnly(t, "it upgrades through versions with different pool metadata")
	t.Parallel()
	const name = "acc-upgrade-pool-metadata"
	from := boundsVersion("gpu-chain", "dddddddd", 2)
	to := boundsVersion("gpu-chain", "dddddddd", 3)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: poolConfig(name, from, 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(clusterAddr, "node_pool.workers.labels.accelerator", "gpu"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.workers.labels.workload"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.effective_taints.0.effect", "PreferNoSchedule"),
				),
			},
			{
				Config: poolConfig(name, to, 1),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             inPlace().PreApply,
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", to),
					resource.TestCheckResourceAttr(clusterAddr, "node_pool.workers.labels.accelerator", "gpu"),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.workers.labels.workload"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.effective_taints.0.effect", "PreferNoSchedule"),
				),
			},
			{Config: poolConfig(name, to, 1), PlanOnly: true},
		},
	})
}

// API v1.3.1 replaced a pool's labels and taints on an upgrade. The plan
// expects an upgrade to keep them, so the apply records the kept sets without
// an inconsistent result, and the next refresh records the platform's. No
// further change is planned.
func TestAccCluster_UpgradeOnV131ChangesNodePoolLabelsAndTaints(t *testing.T) {
	fakeOnly(t, "it upgrades through versions with different pool metadata")
	t.Parallel()
	const name = "acc-upgrade-v131"
	config := func(version string) string {
		return strings.Replace(poolConfig(name, version, 1), "  cluster_type", "  display_name = \"fake-api-v131\"\n  cluster_type", 1)
	}
	from := boundsVersion("gpu-chain", "dddddddd", 2)
	to := boundsVersion("gpu-chain", "dddddddd", 3)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: config(from),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.workers.labels.workload"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.effective_taints.0.effect", "PreferNoSchedule"),
				),
			},
			{
				Config:           config(to),
				ConfigPlanChecks: inPlace(),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", to),
					resource.TestCheckNoResourceAttr(clusterAddr, "node_pool.workers.labels.workload"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.effective_taints.0.effect", "PreferNoSchedule"),
				),
			},
			{
				RefreshState: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.labels.workload", "training"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.effective_taints.0.effect", "NoSchedule"),
				),
			},
			{Config: config(to), PlanOnly: true},
		},
	})
}

func TestAccCluster_UpgradeFromV010KeepsPoolMetadataWithoutRefresh(t *testing.T) {
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, "uses the fake GPU pool's labels and taints")
	t.Setenv("TF_CLI_CONFIG_FILE", mirrorRelease(t, "0.1.0"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	dir := t.TempDir()
	w := walkthroughDir{t: t, name: t.Name(), dir: dir}
	main := filepath.Join(dir, "main.tf")
	config := clusterConfig("acc-prev-metadata-no-refresh", 2)
	writeFile(t, main, requirePrevious("0.1.0")+config)
	w.run("init", "-input=false")
	w.run("apply", "-auto-approve", "-input=false")
	t.Cleanup(func() {
		if out, err := w.try("destroy", "-auto-approve", "-input=false"); err != nil {
			t.Errorf("destroy: %v\n%s", err, out)
		}
	})

	changed := strings.Replace(config, `display_name = "acceptance"`, `display_name = "after upgrade"`, 1)
	writeFile(t, main, requirePrevious(candidateVersion)+changed)
	w.run("init", "-upgrade", "-input=false")
	// The configuration predates `taints`: the apply sends the display name
	// and nothing for the pool, whose ClusterType taints stay.
	renameOnly := clusterWrites(t, clusterAPIPath("acc-prev-metadata-no-refresh"), 1)
	w.run("apply", "-refresh=false", "-auto-approve", "-input=false")
	renameOnly("the first apply after the upgrade")
	state := w.run("state", "show", clusterAddr)
	for _, value := range []string{"effective_taints", "accelerator", "NoSchedule"} {
		if !strings.Contains(state, value) {
			t.Errorf("upgraded pool state is missing %q:\n%s", value, state)
		}
	}
	if regexp.MustCompile(`(?m)^\s*taints\s*=`).MatchString(state) {
		t.Errorf("upgraded pool state records written taints the configuration never wrote:\n%s", state)
	}
	nothing := clusterWrites(t, clusterAPIPath("acc-prev-metadata-no-refresh"))
	mustSay(t, "refreshed plan after the upgrade", w.run("plan", "-input=false"), "No changes.")
	nothing("the refreshed plan after the upgrade")
}

func TestAccCluster_UpgradeFromV010AfterExternalAdvance(t *testing.T) {
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, countsServed)
	t.Setenv("TF_CLI_CONFIG_FILE", mirrorRelease(t, "0.1.0"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	w := walkthroughDir{t: t, name: t.Name(), dir: t.TempDir()}
	main := filepath.Join(w.dir, "main.tf")
	const name = "acc-prev-external-advance"
	path := clusterAPIPath(name)
	config := inferenceConfig(name, 2, 2)
	writeFile(t, main, requirePrevious("0.1.0")+config)
	w.run("init", "-input=false")
	w.run("apply", "-auto-approve", "-input=false")
	t.Cleanup(func() {
		if out, err := w.try("destroy", "-auto-approve", "-input=false"); err != nil {
			t.Errorf("destroy: %v\n%s", err, out)
		}
	})
	if err := postFake(path+"/upgrade", `{}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "active")
	w.run("apply", "-refresh-only", "-auto-approve", "-input=false")
	state := w.run("state", "show", clusterAddr)
	for _, attr := range []string{"cluster_type", "cluster_type_resolved"} {
		if !regexp.MustCompile(fmt.Sprintf(`(?m)^\s*%s\s*= %q$`, attr, inferenceVersion(4))).MatchString(state) {
			t.Fatalf("v0.1.0 did not write version 4 to %s:\n%s", attr, state)
		}
	}

	noWrites := clusterWrites(t, path)
	writeFile(t, main, requirePrevious(candidateVersion)+config)
	if out, err := w.try("init", "-upgrade", "-input=false"); err != nil {
		t.Fatalf("init candidate: %v\n%s", err, out)
	}
	out := w.run("plan", "-out=drift.plan", "-input=false")
	mustSay(t, "unchanged declaration", out, "Warning: Cluster version advanced outside Terraform")
	mustNotSay(t, "unchanged declaration", out, versionRefused, "would replace this cluster")
	if out, err := w.try("apply", "drift.plan"); err != nil {
		t.Fatalf("record declaration: %v\n%s", err, out)
	}
	out = w.run("plan", "-detailed-exitcode", "-input=false")
	mustSay(t, "recorded declaration", out, "No changes.", "Warning: Cluster version advanced outside Terraform")

	writeFile(t, main, requirePrevious(candidateVersion)+inferenceConfig(name, 1, 2))
	refused, err := w.try("apply", "-auto-approve", "-input=false")
	if err == nil {
		t.Errorf("explicit downgrade applied:\n%s", refused)
	}
	mustSay(t, "explicit downgrade", string(refused), "Error: "+versionRefused, "forward-only")
	noWrites("legacy reconciliation and refused downgrade")
}

// v1 to v4 is two upgrades, v2 then v4, skipping the draft, in one apply. Going
// back afterwards plans an update and is refused at apply, rather than
// replacing the cluster.
func TestAccCluster_UpgradesAcrossTwoVersions(t *testing.T) {
	t.Parallel()
	const name = "acc-upgrade"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: inferenceConfig(name, 1, 2),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", inferenceVersion(1)),
					recordTestCheckResourceAttr(clusterAddr, "kubernetes_version", "v1.34.0+k0s.0"),
				),
			},
			{
				Config: inferenceConfig(name, 4, 2),
				// The plan shows the Kubernetes version the upgrade reaches,
				// v4's, rather than "known after apply". The node total is
				// left to the apply, since a new version can bring or drop
				// pools.
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(clusterAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue(clusterAddr, tfjsonpath.New("kubernetes_version"),
						knownvalue.StringExact("v1.35.1+k0s.0")),
					unknownAfterApply(clusterAddr, "node_count"),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "kubernetes_version", "v1.35.1+k0s.0"),
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", inferenceVersion(4)),
					recordTestCheckResourceAttr(clusterAddr, "cluster_type", inferenceVersion(4)),
					recordTestCheckResourceAttr(clusterAddr, "state", "active"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.node_count", "2"),
				),
			},
			{
				Config:   inferenceConfig(name, 4, 2),
				PlanOnly: true,
			},
			{
				Config:           inferenceConfig(name, 2, 2),
				ConfigPlanChecks: inPlace(),
				ExpectError:      regexp.MustCompile(`(?s)different\s+version\s+of\s+its\s+ClusterType.*forward-only.*sent\s+nothing`),
			},
		},
	})
}

// The fake can simulate a changed node total with no pool scaled: gpu-poolgrow's
// second version brings a one-node system pool. node_count has to be unknown
// at plan, so the apply can land the new total. A plan that kept the old total
// known fails this at apply with Terraform's "Provider produced inconsistent
// result after apply". That's the check here, so it has no plan check of its
// own: TestAccCluster_UpgradesAcrossTwoVersions checks the plan.
func TestAccCluster_UpgradeThatBringsAPoolMovesTheNodeTotal(t *testing.T) {
	fakeOnly(t, "it injects a new pool during an upgrade")
	t.Parallel()
	const name = "acc-upgrade-pool-grow"
	from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: poolGrowthConfig(name, from, 2),
				Check:  recordTestCheckResourceAttr(clusterAddr, "node_count", "3"),
			},
			{
				Config:           poolGrowthConfig(name, to, 2),
				ConfigPlanChecks: inPlace(),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", to),
					recordTestCheckResourceAttr(clusterAddr, "node_count", "4"),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.node_count", "2"),
				),
			},
			{Config: poolGrowthConfig(name, to, 2), PlanOnly: true},
		},
	})
}

// v2 to v5 passes v4 and then fails. State records v4, the version the cluster
// reached. A configuration pinned to v4 plans the wait for the `failed`
// cluster, and with `on_failed = "keep"` plans clean, and the cluster is still
// there to destroy.
func TestAccCluster_UpgradeStopsAtAFailedStep(t *testing.T) {
	t.Parallel()
	const name = "acc-upgrade-fails"
	config := func(version int) string {
		return strings.Replace(inferenceConfig(name, version, 2), "  }\n}\n", "  }\n  on_create_timeout = \"keep\"\n}\n", 1)
	}
	kept := func(version int) string {
		return strings.Replace(config(version), "  on_create_timeout", "  on_failed         = \"keep\"\n  on_create_timeout", 1)
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: config(2)},
			{
				Config: config(5),
				// The runtime event log's warning and error come before the
				// advice, through the fake's listClusterRuntimeEvents.
				// Terraform wraps the detail, so any space may be a newline.
				ExpectError: regexp.MustCompile(`(?s)` + strings.ReplaceAll(strings.Join([]string{
					`failed at version 4 of its ClusterType`,
					`the last 2 of 2:`,
					`warn control-plane, updating-cluster: control-plane replicas did not report ready`,
					`error cluster, updating-cluster: the upgrade to clusterType version 5 did not reconcile`,
					`does not retry`, `Nothing was deleted`,
				}, ".*"), " ", `\s+`)),
			},
			{
				Config:             config(4),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(clusterAddr, plancheck.ResourceActionUpdate),
				}},
			},
			{
				Config:             kept(4),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true, // records on_failed
			},
			{
				// The cluster data source reads the same failure afterwards.
				Config: kept(4) + fmt.Sprintf(`
data %q "read" {
  id = %q
}
`, clusterType, name),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterDataAddr, "state", "failed"),
					recordTestCheckResourceAttr(clusterDataAddr, "operation.status", "failed"),
					resource.TestCheckNoResourceAttr(clusterDataAddr, "upgrade_target_version_id"),
					recordTestCheckResourceAttr(clusterDataAddr, "cluster_type", inferenceVersion(4)),
					recordTestCheckResourceAttr(clusterDataAddr, "kubernetes_version", "v1.35.1+k0s.0"),
					recordTestCheckResourceAttr(clusterAddr, "kubernetes_version", "v1.35.1+k0s.0"),
				),
			},
			{
				Config:      config(5),
				ExpectError: regexp.MustCompile(`(?s)does\s+not\s+retry\s+an\s+upgrade\s+from\s+` + "`failed`" + `.*sent\s+nothing`),
			},
		},
	})
}

// v2 allows at most four workers. With six, the upgrade is refused and says
// which pool and why. Shrinking to three in the same apply works, because the
// decrease goes first.
func TestAccCluster_UpgradeAndScaleDownInOneApply(t *testing.T) {
	t.Parallel()
	const name = "acc-upgrade-shrink"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: inferenceConfig(name, 1, 6)},
			{
				Config:      inferenceConfig(name, 2, 6),
				ExpectError: regexp.MustCompile(`(?s)"workers"\s+has\s+6\s+nodes.*version\s+2\s+allows\s+1\s+to\s+4`),
			},
			{
				Config:           inferenceConfig(name, 2, 3),
				ConfigPlanChecks: inPlace(),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", inferenceVersion(2)),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.node_count", "3"),
				),
			},
			{
				Config:   inferenceConfig(name, 2, 3),
				PlanOnly: true,
			},
		},
	})
}

// A cluster_type that is only known at apply, here from another resource, can
// still move the cluster to another version.
func TestAccCluster_UpgradesToAVersionKnownOnlyAtApply(t *testing.T) {
	t.Parallel()
	const name = "acc-upgrade-unknown"
	config := func(version int) string {
		return fmt.Sprintf(`
resource "terraform_data" "v" {
  input = %q
}
resource %q "test" {
  id           = %q
  cluster_type = terraform_data.v.output
}
`, inferenceVersion(version), clusterType, name)
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: config(1)},
			{
				Config: config(2),
				Check:  recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", inferenceVersion(2)),
			},
		},
	})
}

// Each version can move a pool's minimum or maximum. A scale is checked
// against the version the cluster is on and an upgrade against the one it
// moves to, so each count change and the upgrade have to go in the order the
// bounds admit. All four directions, each in one apply.
func TestAccCluster_UpgradeOrdersScalesByBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, from, to string
		have, want     int
	}{
		{"max lowered", inferenceVersion(1), inferenceVersion(2), 6, 3},
		{"max raised", inferenceVersion(2), inferenceVersion(4), 4, 8},
		{"min raised", boundsVersion("gpu-minraise", "bbbbbbbb", 1), boundsVersion("gpu-minraise", "bbbbbbbb", 2), 2, 3},
		{"min lowered", boundsVersion("gpu-minlower", "cccccccc", 1), boundsVersion("gpu-minlower", "cccccccc", 2), 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "acc-order-" + regexp.MustCompile(" ").ReplaceAllString(tc.name, "-")
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(clusterType, clusterPath),
				Steps: []resource.TestStep{
					{Config: poolConfig(name, tc.from, tc.have)},
					{
						Config:           poolConfig(name, tc.to, tc.want),
						ConfigPlanChecks: inPlace(),
						Check: resource.ComposeAggregateTestCheckFunc(
							recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", tc.to),
							recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.node_count", fmt.Sprint(tc.want)),
						),
					},
					{Config: poolConfig(name, tc.to, tc.want), PlanOnly: true},
				},
			})
		})
	}
}

// A count read from another resource is unknown at plan, so the route is
// checked at apply. Here the count is what makes the raised minimum fit.
func TestAccCluster_UpgradeWithACountKnownOnlyAtApply(t *testing.T) {
	t.Parallel()
	const name = "acc-order-unknown-count"
	cfg := func(ref string, workers int) string {
		return fmt.Sprintf(`
resource "terraform_data" "workers" {
  input = %d
}

resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool = {
    "workers" = { node_count = terraform_data.workers.output }
  }
}
`, workers, clusterType, name, ref)
	}
	from, to := boundsVersion("gpu-minraise", "bbbbbbbb", 1), boundsVersion("gpu-minraise", "bbbbbbbb", 2)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: cfg(from, 2)},
			{
				Config:           cfg(to, 3),
				ConfigPlanChecks: inPlace(),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", to),
					recordTestCheckResourceAttr(clusterAddr, "node_pool.workers.node_count", "3"),
				),
			},
		},
	})
}

// A route some step cannot take is refused at apply, before any of it runs:
// gpu-chain's version 3 allows one worker, and its version 4 is BMaaS-only.
func TestAccCluster_UpgradeRefusesARouteAtApply(t *testing.T) {
	t.Parallel()
	const name = "acc-upgrade-route"
	chain := func(n int) string { return boundsVersion("gpu-chain", "dddddddd", n) }
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: poolConfig(name, chain(1), 2)},
			{
				Config:           poolConfig(name, chain(3), 2),
				ConfigPlanChecks: inPlace(),
				ExpectError:      regexp.MustCompile(`(?s)"workers".*version\s+3\s+allows\s+1\s+to\s+1.*sent\s+nothing`),
			},
			{
				Config:           poolConfig(name, chain(5), 1),
				ConfigPlanChecks: inPlace(),
				ExpectError:      regexp.MustCompile(`(?s)Version\s+4\s+is\s+the\s+next\s+available.*no\s+Kubernetes\s+configuration.*sent\s+nothing`),
			},
			{
				Config:           poolConfig(name, chain(3), 1),
				ConfigPlanChecks: inPlace(),
				Check:            recordTestCheckResourceAttr(clusterAddr, "cluster_type_resolved", chain(3)),
			},
		},
	})
}

// A `cluster_type` written under another origin names the same ClusterType
// as state's when the platform's binding is a path, so a later version under
// a third origin is an in-place upgrade. The replacement guard used to
// compare with state's spelling and refuse it as a replacement, next to the
// plan's warning that it upgrades.
func TestAccCluster_PinUnderAnotherOriginUpgradesInPlace(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-upgrade-other-origin"
	c := newCLIRun(t)
	c.write(inferenceConfig(name, 2, 2))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the create failed:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	c.write(poolConfig(name, "https://elsewhere.test"+inferenceVersion(2), 2))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the apply under another origin failed:\n%s", out)
	}

	c.write(poolConfig(name, endpoint+inferenceVersion(4), 2))
	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan of the upgrade was refused:\n%s", out)
	}
	mustSay(t, "the plan", out, "This plan upgrades the cluster in 1 step", "0 to add, 1 to change, 0 to destroy")
	mustNotSay(t, "the plan", out, "would replace this cluster")
	if out, ok = c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the upgrade failed:\n%s", out)
	}
	mustSay(t, "the upgrade", out, "0 added, 1 changed, 0 destroyed")
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the plan after the upgrade exited %d, want 0:\n%s", code, out)
	}
}
