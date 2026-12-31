package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// The display name carries a marker that tells the fake which scale refusal to
// answer with. They are listed in internal/tools/fakeapi.
func markedInstanceGroupConfig(name, marker string, size int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance %s"
  node_pool = {
    "`+accWorkerPool+`" = { size = %d }
  }
}
`, instanceGroupType, name, clusterTypeRef, marker, size)
}

// The platform answers a scale it will admit shortly with a 409 or a 503. The
// apply waits those out instead of failing.
func TestAccInstanceGroup_ScaleWaitsOutTransientRefusals(t *testing.T) {
	t.Parallel()
	for name, marker := range map[string]string{
		"acc-settling":     "fake-scale-settling",
		"acc-settling-v14": "fake-scale-settling fake-api-v1.4",
		"acc-unconfirmed":  "fake-scale-unconfirmed",
	} {
		t.Run(marker, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
				Steps: []resource.TestStep{
					{Config: markedInstanceGroupConfig(name, marker, 1)},
					{
						Config: markedInstanceGroupConfig(name, marker, 2),
						Check: recordTestCheckResourceAttr(
							instanceGroupAddr, "node_pool."+accWorkerPool+".size", "2"),
					},
				},
			})
		})
	}
}

// A refusal that retrying cannot clear fails the apply at once, and the
// diagnostic says what to change.
func TestAccInstanceGroup_ScaleRefusalsSayWhatToDo(t *testing.T) {
	t.Parallel()
	for marker, expect := range map[string]*regexp.Regexp{
		"fake-scale-over-quota": regexp.MustCompile(
			`(?s)requested 2, admissible 1, binding scope project.*at most 1 host`),
		"fake-scale-refuses-RESERVATION_DRIFTED": regexp.MustCompile(`(?s)RESERVATION_DRIFTED.*administrator`),
	} {
		t.Run(marker, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
				Steps: []resource.TestStep{
					{
						Config: markedInstanceGroupConfig("acc-refused", marker, 2),
					},
					{Config: markedInstanceGroupConfig("acc-refused", marker, 4), ExpectError: expect},
				},
			})
		})
	}
}

func TestAccInstanceGroup_RefusedScaleReportsWhyAndKeepsTheRequestedSize(t *testing.T) {
	fakeOnly(t, "it drives the fake's refused scale outcome")
	t.Parallel()
	const name, marker = "acc-group-refused-scale", "fake-scale-refused-unchanged"
	// Read the CLI output because the acceptance harness does not expose plan warnings.
	c := newCLIRun(t)
	c.write(markedInstanceGroupConfig(name, marker, 2))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()

	c.write(markedInstanceGroupConfig(name, marker, 3))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("the refused scale exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the refused scale", out, "The instance group scale failed", "INSUFFICIENT_CAPACITY",
		"no GPU servers are available", "Apply again")

	out, code = c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Fatalf("the plan after the refusal exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "the plan after the refusal", out,
		"size = 2 -> 3", "0 to add, 1 to change, 0 to destroy")
}

func TestAccInstanceGroup_PartialScale(t *testing.T) {
	fakeOnly(t, "it drives the fake's partial scale outcomes")
	t.Parallel()
	for _, tc := range []struct{ outcome, reason string }{
		{"timeout", "TIMEOUT"},
		{"cancel", "CANCELLED"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			name, marker := "acc-group-partial-"+tc.outcome, "fake-scale-partial-"+tc.outcome
			c := newCLIRun(t)
			c.write(markedInstanceGroupConfig(name, marker, 1))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()

			c.write(markedInstanceGroupConfig(name, marker, 3))
			checkPartialScale(t, c, instanceGroupAddr, "size", "The instance group scale failed",
				tc.reason, "Only 1 additional host was reserved.", "Apply again")
			mustSay(t, "plan before correction", c.must("plan"), "size = 2 -> 3")
			// A correction that another caller already made leaves only the growth.
			path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/" + name
			if err := postFake(path+"/scale", fmt.Sprintf(`{"nodePools":[{"nodePool":%q,"size":2}]}`, accWorkerPool)); err != nil {
				t.Fatal(err)
			}
			c.must("apply", "-auto-approve")
			c.must("plan", "-detailed-exitcode")
		})
	}
}

func TestAccInstanceGroup_ScalesASiblingAfterARefusedScale(t *testing.T) {
	fakeOnly(t, "it drives the fake's refused scale outcome")
	t.Parallel()
	const name = "acc-group-sibling-scale"
	config := func(marker string, gpu, cpu int) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    gpu-workers = { size = %d }
    cpu-workers = { size = %d }
  }
}
`, instanceGroupType, name, "/v1/regions/"+accRegion+"/compute/cluster-types/mixed-cpu-gpu", marker, gpu, cpu)
	}
	c := newCLIRun(t)
	const refused = "acceptance fake-scale-refused-gpu-workers"
	c.write(config(refused, 2, 1))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()

	c.write(config(refused, 3, 1))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("the refused scale exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the refused scale", out, "The instance group scale failed", "INSUFFICIENT_CAPACITY")

	c.write(config("acceptance sibling scale", 2, 2))
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	checkSiblingScaleCounts(t, name, 2)

	c.write(config("acceptance sibling scale", 3, 2))
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	checkSiblingScaleCounts(t, name, 3)
}

func checkSiblingScaleCounts(t *testing.T, name string, gpu int) {
	t.Helper()
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/" + name
	status, body, err := readFake(path)
	if err != nil || status != http.StatusOK {
		t.Fatalf("read group: HTTP %d, %v", status, err)
	}
	var group struct {
		StateReason string `json:"stateReason"`
		NodePools   []struct {
			NodePool      string `json:"nodePool"`
			DesiredCount  int    `json:"desiredCount"`
			ReadyCount    int    `json:"readyCount"`
			NotReadyCount int    `json:"notReadyCount"`
		} `json:"nodePools"`
	}
	if err := json.Unmarshal(body, &group); err != nil {
		t.Fatalf("decode group: %v", err)
	}
	counts := make(map[string][2]int)
	for _, pool := range group.NodePools {
		counts[pool.NodePool] = [2]int{pool.DesiredCount, pool.ReadyCount + pool.NotReadyCount}
	}
	if group.StateReason != "" || counts["gpu-workers"] != [2]int{gpu, gpu} || counts["cpu-workers"] != [2]int{2, 2} {
		t.Fatalf("after scaling to %d GPU and 2 CPU hosts, reason = %q, desired and held counts = %v", gpu, group.StateReason, counts)
	}
}

// A group deleted while it is still creating reads creating, then failed, then
// is gone. Destroying one whose create timed out has to wait through that.
func TestAccInstanceGroup_DestroyAfterACreateTimeout(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
resource %q "test" {
  id           = "acc-stuck"
  cluster_type = %q
  display_name = "acceptance fake-creates-forever"
  node_pool = {
    "`+accWorkerPool+`" = { size = 1 }
  }
  timeouts {
    create = "1s"
  }
}
`, instanceGroupType, clusterTypeRef)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile(`is still being created`)},
		},
	})
}

// The platform refuses to delete an instance group while it's `updating`,
// with a CONFLICT_IN_USE 409, and says to retry once the group is `active` or
// `failed`. A destroy that finds a scale running waits for it to finish and
// then deletes the group. The scale is sent outside Terraform, as another run
// would send it, so each destroy skips its refresh, as the plan's refusal of
// the changed `node_pool` says to. That also leaves the read before the DELETE
// the first of the two the fake takes to finish a scale.
func TestAccInstanceGroup_DestroyWaitsOutAScale(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-destroy-mid-scale"
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/" + name
	c := newCLIRun(t)
	c.write(instanceGroupConfig(name, 1))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("apply failed:\n%s", out)
	}
	destroyed := false
	t.Cleanup(func() {
		if destroyed {
			return
		}
		if out, ok := c.run("destroy", "-auto-approve", "-refresh=false"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})

	if err := postFake(path+"/scale", `{"nodePools":[{"nodePool":"`+accWorkerPool+`","size":2}]}`); err != nil {
		t.Fatalf("scale: %v", err)
	}
	out, ok := c.run("destroy", "-auto-approve", "-refresh=false")
	if !ok {
		t.Fatalf("the destroy of a group mid-scale failed:\n%s", out)
	}
	destroyed = true
	if status, _, err := readFakeStore(path); err != nil || status != http.StatusNotFound {
		t.Errorf("the group is still on the platform after the destroy: %d %v", status, err)
	}
}

// pooledInstanceGroupConfig is a group naming the given pools, read back
// through the data source so a check sees every pool the platform holds.
func pooledInstanceGroupConfig(name, pools string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool    = { %s }
}

data %q "read" {
  id         = %q
  depends_on = [%s.test]
}
`, instanceGroupType, name, clusterTypeRef, pools, instanceGroupType, name, instanceGroupType)
}

// The platform creates every pool on the ClusterType, so a pool `node_pool`
// starts naming is already on the group. At the platform's size it is adopted
// with nothing sent, and larger it is scaled, in place either way. Smaller
// would need a shrink, which is a replacement, and an id the group doesn't
// have is refused at apply.
func TestAccInstanceGroup_NamesAPoolItAlreadyHas(t *testing.T) {
	t.Parallel()
	update := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(instanceGroupAddr, plancheck.ResourceActionUpdate),
	}}
	for name, tc := range map[string]struct {
		added string
		want  string
	}{
		// gpu-training's control-plane is 1 and gpu-workers 2 by default.
		"acc-adopt-same":  {`"` + accWorkerPool + `" = { size = 2 }`, "2"},
		"acc-adopt-grown": {`"` + accWorkerPool + `" = { size = 3 }`, "3"},
	} {
		t.Run(name, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
				Steps: []resource.TestStep{
					{Config: pooledInstanceGroupConfig(name, `"control-plane" = { size = 1 }`)},
					{
						Config:           pooledInstanceGroupConfig(name, `"control-plane" = { size = 1 }, `+tc.added),
						ConfigPlanChecks: update,
						Check: resource.ComposeAggregateTestCheckFunc(
							recordTestCheckResourceAttr(instanceGroupAddr, "node_pool."+accWorkerPool+".size", tc.want),
							recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools."+accWorkerPool+".desired_count", tc.want),
							recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools.control-plane.desired_count", "1"),
						),
					},
				},
			})
		})
	}
}

func TestAccInstanceGroup_NamesAPoolItCantAdopt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		added string
		want  *regexp.Regexp
		plans bool
	}{
		"acc-adopt-smaller": {`"` + accWorkerPool + `" = { size = 1 }`, regexp.MustCompile("Changing `node_pool` would replace"), false},
		"acc-adopt-unknown": {`"cpu-workers" = { size = 1 }`, regexp.MustCompile(`has no pool "cpu-workers"`), true},
	} {
		t.Run(name, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
				Steps: []resource.TestStep{
					{Config: pooledInstanceGroupConfig(name, `"control-plane" = { size = 1 }`)},
					{
						Config:      pooledInstanceGroupConfig(name, `"control-plane" = { size = 1 }, `+tc.added),
						PlanOnly:    !tc.plans,
						ExpectError: tc.want,
					},
				},
			})
		})
	}
}

// A pool a later ClusterType version brings isn't created on a group bound to
// an earlier one. gpu-poolgrow's version 2 adds a `system` pool.
func TestAccInstanceGroup_GetsOnlyItsVersionsPools(t *testing.T) {
	t.Parallel()
	const name = "acc-version-pools"
	config := fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = "/v1/regions/`+accRegion+`/compute/cluster-types/gpu-poolgrow/versions/eeeeeeee-0000-4000-8000-000000000001"
  node_pool    = { "workers" = { size = 2 } }
}

data %q "read" {
  id         = %q
  depends_on = [%s.test]
}
`, instanceGroupType, name, instanceGroupType, name, instanceGroupType)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{{
			Config: config,
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools.%", "2"),
				recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools.control-plane.desired_count", "1"),
				resource.TestCheckNoResourceAttr(instanceGroupDataAddr, "node_pools.system.desired_count"),
			),
		}},
	})
}

func TestAccInstanceGroup_NamedShrinkAndGrowthRecovery(t *testing.T) {
	fakeOnly(t, "it checks scale requests and host identities against the fake")
	t.Parallel()
	t.Run("named shrink", checkNamedGroupShrink)
	t.Run("growth recovery", checkGroupGrowthRecovery)
	t.Run("accept held counts", checkGroupAcceptHeldCounts)
	t.Run("growth after another caller's shortfall", checkShortGroupGrowth)
}

func checkNamedGroupShrink(t *testing.T) {
	const name = "acc-group-named-shrink"
	const releaseRevision = "2026-09-21T00:01:01Z"
	c := newCLIRun(t)
	groupPath := instanceGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	hostsPath := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instances"
	// Use an offset page for the seed snapshot. The fake sends one host per cursor page.
	listPath := hostsPath + "?instanceGroupId=" + name + "&limit=200"
	moduleDir := filepath.Join(c.dir, "group")
	if err := os.Mkdir(moduleDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(moduleDir, "main.tf"), fmt.Sprintf(`
terraform {
  required_providers {
    k0rdent = { source = "k0rdent/k0rdent" }
  }
}
variable "size" { type = number }
variable "release" { type = set(string) }
resource %q "test" {
  id                = %q
  cluster_type      = %q
  node_pool         = { %q = { size = var.size } }
  release_instances = length(var.release) == 0 ? {} : { %q = var.release }
}
output "id" {
  value = k0rdent_instance_group.test.id
}
`, instanceGroupType, name, clusterTypeRef, accWorkerPool, accWorkerPool))
	config := func(size int, release string) string {
		return fmt.Sprintf(`
module "group" {
  source  = "./group"
  size    = %d
  release = %s
}
data "k0rdent_instances" "peers" {
  instance_group = module.group.id
  depends_on     = [module.group]
}
output "hosts" {
  value = data.k0rdent_instances.peers.ids
}
`, size, release)
	}
	c.write(config(3, "[]"))
	c.must("get")
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, groupPath)
	code, raw := sendFake(t, http.MethodGet, listPath, "")
	var page struct {
		Instances []struct{ ID, NodePool string }
	}
	if code != http.StatusOK || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("list hosts: %d %s", code, raw)
	}
	var workers, peers []string
	for _, host := range page.Instances {
		if host.NodePool == accWorkerPool {
			workers = append(workers, host.ID)
		} else {
			peers = append(peers, host.ID)
		}
	}
	if len(workers) != 3 {
		t.Fatalf("want three initial hosts in %s, got %v", accWorkerPool, workers)
	}
	named := workers[1]
	peers = append(peers, workers[0], workers[2])
	slices.Sort(peers)
	var accepted, eligible atomic.Bool
	var writes atomic.Int32
	// This endpoint fixture implements the pinned named-removal response on top
	// of the fake's allocated hosts. The real fake still handles create and delete.
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		switch resp.Request.URL.Path {
		case groupPath:
			return editClusterRead(resp, groupPath, func(row map[string]any) int {
				if accepted.Load() && row["state"] == "active" {
					if !setFixtureGroupCount(t, row, 2) {
						return http.StatusInternalServerError
					}
					row["updatedAt"] = releaseRevision
				}
				return http.StatusOK
			})
		case hostsPath:
			if accepted.Load() {
				return editClusterRead(resp, hostsPath, func(row map[string]any) int {
					instances, ok := fixtureRows(t, row, "instances")
					if !ok {
						return http.StatusInternalServerError
					}
					row["instances"] = slices.DeleteFunc(instances, func(host map[string]any) bool {
						return host["id"] == named
					})
					return http.StatusOK
				})
			}
			if eligible.Load() {
				return editClusterRead(resp, hostsPath, func(row map[string]any) int {
					instances, ok := fixtureRows(t, row, "instances")
					if !ok {
						return http.StatusInternalServerError
					}
					for _, host := range instances {
						if host["id"] == named {
							host["state"] = "not_provisioned"
						}
					}
					return http.StatusOK
				})
			}
		case hostsPath + "/" + named:
			return editClusterRead(resp, hostsPath+"/"+named, func(row map[string]any) int {
				if accepted.Load() {
					return http.StatusGone
				}
				if eligible.Load() {
					row["state"] = "not_provisioned"
				}
				return http.StatusOK
			})
		}
		return nil
	}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, groupPath) {
			writes.Add(1)
		}
		if r.Method != http.MethodPost || r.URL.Path != groupPath+"/scale" {
			return false
		}
		var body struct {
			InstancesToDelete []string
			NodePools         json.RawMessage
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || !slices.Equal(body.InstancesToDelete, []string{named}) || body.NodePools != nil {
			t.Errorf("scale body did not select only %s: %+v", named, body)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return true
		}
		status, raw := sendFake(t, http.MethodGet, groupPath, "")
		var row map[string]any
		if status != http.StatusOK || json.Unmarshal(raw, &row) != nil {
			t.Errorf("could not read the group for the scale receipt: %d %s", status, raw)
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		if !setFixtureGroupCount(t, row, 2) {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		row["updatedAt"] = releaseRevision
		row["state"], row["executionId"] = "updating", "named-removal"
		accepted.Store(true)
		writeAcceptanceFixture(t, w, row)
		return true
	})
	c.destroyOnCleanup()
	release := fmt.Sprintf("[%q]", named)
	c.write(config(2, release))
	plan := c.must("plan", "-out=release.tfplan")
	mustSay(t, "named release plan", plan, "Instance group will release named hosts", named)

	out, code := c.runCode("apply", "release.tfplan")
	if code != 1 || writes.Load() != 0 {
		t.Fatalf("an ineligible host must fail with zero writes, got %d writes and exit %d:\n%s", writes.Load(), code, out)
	}
	mustSay(t, "ineligible named host", out, "not_provisioned")
	eligible.Store(true)
	c.must("apply", "-auto-approve")
	var got []string
	if hosts := c.must("output", "-json", "hosts"); json.Unmarshal([]byte(hosts), &got) != nil || !slices.Equal(got, peers) {
		t.Fatalf("hosts after shrink: %s, want %v", hosts, peers)
	}
	if writes.Load() != 1 || fakeUID(t, groupPath) != uid {
		t.Fatalf("shrink sent %d writes or changed the group UID", writes.Load())
	}
	mustSay(t, "recorded group UID", c.must("state", "show", "module.group."+instanceGroupAddr), uid)
	c.must("plan", "-detailed-exitcode")
	c.write(config(1, release))
	out, code = c.runCode("plan")
	if code != 1 || writes.Load() != 1 {
		t.Fatalf("stale name must retain the count-only guard, got exit %d with %d writes:\n%s", code, writes.Load(), out)
	}
	mustSay(t, "count-only decrease after named release", out, "Changing `node_pool` would replace")

	addr := "module.group." + instanceGroupAddr
	c.write(config(2, "[]"))
	c.must("state", "rm", addr)
	c.must("import", addr, name)
	imported := c.must("state", "show", addr)
	mustSay(t, "imported group UID", imported, uid)
	if strings.Contains(imported, "release_instances") {
		t.Fatalf("import should leave release intent unset:\n%s", imported)
	}
	c.must("plan", "-refresh=false")
	if writes.Load() != 1 {
		t.Fatalf("import and plan must leave the hosts untouched, got %d writes", writes.Load())
	}
}

func setFixtureGroupCount(t *testing.T, row map[string]any, size int) bool {
	t.Helper()
	pools, ok := fixtureRows(t, row, "nodePools")
	if !ok {
		return false
	}
	for _, pool := range pools {
		if pool["nodePool"] == accWorkerPool {
			pool["desiredCount"], pool["readyCount"], pool["notReadyCount"] = size, size, 0
		}
	}
	return true
}

func fixtureRows(t *testing.T, row map[string]any, field string) ([]map[string]any, bool) {
	t.Helper()
	raw, ok := row[field].([]any)
	if !ok {
		t.Errorf("fixture field %q must be an array, got %T", field, row[field])
		return nil, false
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, value := range raw {
		item, ok := value.(map[string]any)
		if !ok {
			t.Errorf("fixture field %q must contain objects, got %T", field, value)
			return nil, false
		}
		rows = append(rows, item)
	}
	return rows, true
}

func checkGroupGrowthRecovery(t *testing.T) {
	const name, marker = "acc-group-growth-recovery", "fake-scale-partial-timeout"
	c := newCLIRun(t)
	path := instanceGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	var corrections, growths atomic.Int32
	var interrupt, failRead atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == path+"/scale" &&
			resp.StatusCode == http.StatusOK && interrupt.CompareAndSwap(true, false) {
			failRead.Store(true)
		}
		return nil
	}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == path && failRead.Load() {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		if r.Method == http.MethodPost && r.URL.Path == path+"/scale" {
			raw, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var body struct{ NodePools []struct{ Size int } }
			if err != nil || json.Unmarshal(raw, &body) != nil || len(body.NodePools) != 1 {
				t.Errorf("unexpected scale request: %s", raw)
			} else if body.NodePools[0].Size == 2 {
				corrections.Add(1)
			} else {
				growths.Add(1)
			}
		}
		return false
	})
	c.write(markedInstanceGroupConfig(name, marker, 1))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	uid := fakeUID(t, path)
	c.write(markedInstanceGroupConfig(name, marker, 3))
	checkPartialScale(t, c, instanceGroupAddr, "size", "The instance group scale failed", "TIMEOUT")

	interrupt.Store(true)
	out, code := c.runCode("apply", "-auto-approve")
	failRead.Store(false)
	if code != 1 || corrections.Load() != 1 || growths.Load() != 1 {
		t.Fatalf("wanted an interrupted correction before growth: %d, %d corrections, %d growths:\n%s", code, corrections.Load(), growths.Load(), out)
	}
	c.must("apply", "-auto-approve")
	if corrections.Load() != 1 || growths.Load() != 2 || c.cliInstance(instanceGroupAddr).Attributes.UID != uid {
		t.Fatalf("recovery sent %d corrections and %d growths or changed the group UID", corrections.Load(), growths.Load())
	}
	c.must("plan", "-detailed-exitcode")
}

func checkGroupAcceptHeldCounts(t *testing.T) {
	const name, marker = "acc-group-accept-held", "fake-scale-partial-timeout"
	c := newCLIRun(t)
	c.write(markedInstanceGroupConfig(name, marker, 1))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()

	c.write(markedInstanceGroupConfig(name, marker, 3))
	checkPartialScale(t, c, instanceGroupAddr, "size", "The instance group scale failed", "TIMEOUT")

	c.write(markedInstanceGroupConfig(name, marker, 2))
	c.must("plan", "-detailed-exitcode")

	c.write(markedInstanceGroupConfig(name, "capacity available", 4))
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
}

// checkShortGroupGrowth checks a group created outside this configuration with
// fewer hosts than requested. Before growing the pool, the provider must reset
// its desired size to the current host count.
func checkShortGroupGrowth(t *testing.T) {
	const name, marker = "acc-group-short-growth", "fake-pool-short"
	c := newCLIRun(t)
	path := instanceGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	var writes atomic.Int32
	proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, path+"/") {
			writes.Add(1)
		}
		return false
	})
	c.write(markedInstanceGroupConfig(name, marker, 2))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	c.write(markedInstanceGroupConfig(name, marker, 4))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || writes.Load() != 2 {
		t.Fatalf("sent %d scales with exit %d, want a correction and a growth that falls short again:\n%s", writes.Load(), code, out)
	}
	mustSay(t, "short growth", out, "The instance group scale failed", "Apply again")
}

func TestAccInstanceGroup_MissingPoolWarnsUntilApply(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it checks the fake catalog's instance group pools")
	const name = "acc-missing-update-pool"
	c := newCLIRun(t)
	pools := `"` + accWorkerPool + `" = { size = 2 }`
	c.write(pooledInstanceGroupConfig(name, pools))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() {
		c.write(pooledInstanceGroupConfig(name, pools))
		c.must("destroy", "-auto-approve")
	})
	const extra = `, extras = { size = 1 }`
	inPlace := pooledInstanceGroupConfig(name, pools+extra)
	c.write(inPlace)
	const missing = "Instance group \"" + name + "\" has no pool \"extras\""
	c.step("plan the missing pool", 0, "Warning: "+missing, "plan")
	c.step("apply the missing pool", 1, "Error: "+missing, "apply", "-auto-approve")
	replacement := strings.Replace(inPlace, "size = 2", "size = 1", 1)
	c.write(strings.Replace(replacement, "  cluster_type =", "  allow_replace = true\n  cluster_type =", 1))
	c.step("plan the shrink with a missing pool", 1, "Error: "+missing, "plan")
	c.step("plan destroy with the shrink and a missing pool", 1, "Error: "+missing, "plan", "-destroy")
	c.write(inPlace)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
	awaitFakeGone(t, projectAPIPath("/compute/instance-groups/"+name))
}
