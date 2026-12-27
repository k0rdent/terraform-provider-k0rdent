package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

var networksType = provider.ResourceName("networks")

// ownProject makes a project for t alone, and deletes it once the test is
// done. A test that reads a whole list in its project needs one, and so does
// one with a VPC binding, which lists every security group: an offset list
// skips a row when a test beside it deletes one ahead of it between two pages.
func ownProject(t *testing.T, id string) string {
	t.Helper()
	if os.Getenv("TF_ACC") == "" {
		return id
	}
	if err := postFake("/v1/regions/global/organizations/"+accOrg+"/projects",
		fmt.Sprintf(`{"id":%q,"region":"`+accRegion+`"}`, id)); err != nil {
		t.Fatalf("making the project %s: %v", id, err)
	}
	t.Cleanup(func() {
		if realAPI && !emptyProject(t, id) {
			return
		}
		path := projectPath(map[string]string{"organization_id": accOrg, "id": id})
		if status, body, err := callFake(http.MethodDelete, path); err != nil || status/100 != 2 {
			t.Errorf("deleting the project %s answered %d: %v %s", id, status, err, body)
			return
		}
		// The delete settles as the project is read, and a run with -count
		// makes it again.
		var delay time.Duration
		if realAPI {
			delay = time.Second
		}
		if testwait.Retry(context.WithoutCancel(t.Context()), 200, 0, func(_ int) (bool, time.Duration) {
			status, _, err := readFake(path)
			return err != nil || status == http.StatusNotFound, delay
		}) {
			return
		}
		t.Errorf("the project %s is still there after its delete", id)
	})
	return id
}

// projectCollections are the lists a test can leave an object in.
var projectCollections = []struct {
	path, field string
}{
	{"compute/instance-groups", "instanceGroups"}, {"compute/clusters", "clusters"},
	{"networking/vpcs", "vpcs"}, {"networking/networks", "networks"},
	{"networking/security-groups", "securityGroups"}, {"storage/file-stores", "fileStores"},
}

// emptyProject deletes what a test left in its own project, fails the test
// naming it, and says whether the project is empty. A real API keeps a deleted
// project's objects under its id, so the project made again by the next run
// gets them back, and the stack check, which lists projects that exist, cannot
// see them. So a project that still holds something is kept, where the stack
// check names it.
func emptyProject(t *testing.T, id string) bool {
	t.Helper()
	base := "/v1/regions/" + accRegion + "/projects/" + id + "/"
	left := func() ([]string, error) {
		var paths []string
		for _, collection := range projectCollections {
			c := collection.path
			status, body, err := readFake(base + c)
			if err != nil {
				return nil, fmt.Errorf("reading inventory %s: %w", c, err)
			}
			if status != http.StatusOK {
				return nil, fmt.Errorf("reading inventory %s answered %d: %s", c, status, body)
			}
			var lists map[string]json.RawMessage
			if err := json.Unmarshal(body, &lists); err != nil {
				return nil, fmt.Errorf("decoding inventory %s: %w", c, err)
			}
			raw, ok := lists[collection.field]
			if !ok && collection.field == "fileStores" {
				var count struct {
					TotalCount int `json:"totalCount"`
				}
				if err := json.Unmarshal(body, &count); err != nil {
					return nil, fmt.Errorf("decoding inventory %s totalCount: %w", c, err)
				}
				if count.TotalCount > 0 {
					return nil, fmt.Errorf("decoding inventory %s: missing fileStores with totalCount %d", c, count.TotalCount)
				}
				continue
			}
			if !ok || bytes.Equal(raw, []byte("null")) {
				return nil, fmt.Errorf("decoding inventory %s: missing or null %s", c, collection.field)
			}
			var items []struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, fmt.Errorf("decoding inventory %s %s: %w", c, collection.field, err)
			}
			for _, it := range items {
				if it.ID == "" {
					return nil, fmt.Errorf("decoding inventory %s: %s contains a row without an id", c, collection.field)
				}
				paths = append(paths, base+c+"/"+it.ID)
			}
		}
		return paths, nil
	}
	found, inventoryErr := left()
	if inventoryErr != nil {
		t.Errorf("the project %s is kept: %v", id, inventoryErr)
		return false
	}
	if len(found) == 0 {
		return true
	}
	t.Errorf("the project %s still held %s when the test ended; deleting them", id, strings.Join(found, ", "))
	// An object still being made refuses its delete with 409 until it
	// settles, so each round deletes what is still listed.
	var last string
	deleteListed := func() {
		for _, p := range found {
			if status, body, err := callFake(http.MethodDelete, p); err != nil || status/100 != 2 {
				last = fmt.Sprintf("; deleting %s last answered %d: %v %s", p, status, err, body)
			}
		}
	}
	deleteListed()
	settled := testwait.Retry(context.WithoutCancel(t.Context()), 120, 5*time.Second, func(attempt int) (bool, time.Duration) {
		found, inventoryErr = left()
		if inventoryErr != nil || len(found) == 0 {
			return true, 0
		}
		if attempt < 120 {
			deleteListed()
		}
		return false, 5 * time.Second
	})
	if inventoryErr != nil {
		t.Errorf("the project %s is kept: %v", id, inventoryErr)
		return false
	}
	if settled {
		return true
	}
	t.Errorf("the project %s is kept: it still holds %s%s", id, strings.Join(found, ", "), last)
	return false
}

func TestUnreadInventoryKeepsProject(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"initial", "after child delete", "malformed", "missing", "null", "unusable row"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUnreadInventoryCleanupScenario$", "-test.v")
			cmd.Env = append(environWithout("TF_ACC", realConfirm, "K0RDENT_TEST_UNREAD_INVENTORY"),
				"TF_ACC=", realConfirm+"=", "K0RDENT_TEST_UNREAD_INVENTORY="+scenario)
			out, commandErr := cmd.CombinedOutput()
			if commandErr != nil {
				t.Logf("cleanup scenario returned: %v", commandErr)
			}
			status := "200"
			if scenario == "initial" || scenario == "after child delete" {
				status = "503"
			}
			if !bytes.Contains(out, []byte("CLUSTER INVENTORY "+status)) {
				t.Fatalf("the cleanup did not reach the unread cluster inventory\n%s", out)
			}
			if scenario == "after child delete" && !bytes.Contains(out, []byte("CHILD DELETE")) {
				t.Fatalf("the cleanup did not attempt the child delete\n%s", out)
			}
			if bytes.Contains(out, []byte("PROJECT DELETE")) {
				t.Errorf("cleanup deleted the project after an unread inventory\n%s", out)
			}
			if !bytes.Contains(out, []byte("inventory")) || !bytes.Contains(out, []byte("clusters")) {
				t.Errorf("cleanup did not report the unread inventory\n%s", out)
			}
		})
	}
}

func TestFileStoreInventoryCleanup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, scenario string
		wantDelete     bool
	}{
		{name: "absent", scenario: "fileStores absent", wantDelete: true},
		{name: "absent with zero total", scenario: "fileStores absent with total", wantDelete: true},
		{name: "absent with positive total", scenario: "fileStores absent with positive total"},
		{name: "empty", scenario: "fileStores empty", wantDelete: true},
		{name: "malformed", scenario: "fileStores malformed"},
		{name: "null", scenario: "fileStores null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestUnreadInventoryCleanupScenario$", "-test.v")
			cmd.Env = append(environWithout("TF_ACC", realConfirm, "K0RDENT_TEST_UNREAD_INVENTORY"),
				"TF_ACC=", realConfirm+"=", "K0RDENT_TEST_UNREAD_INVENTORY="+tc.scenario)
			out, commandErr := cmd.CombinedOutput()
			if commandErr != nil {
				t.Logf("cleanup scenario returned: %v", commandErr)
			}
			if got := bytes.Contains(out, []byte("PROJECT DELETE")); got != tc.wantDelete {
				t.Errorf("project delete = %t, want %t\n%s", got, tc.wantDelete, out)
			}
			if !tc.wantDelete && !bytes.Contains(out, []byte("fileStores")) {
				t.Errorf("cleanup did not report the malformed file-store inventory\n%s", out)
			}
		})
	}
}

func TestUnreadInventoryCleanupScenario(t *testing.T) {
	scenario := os.Getenv("K0RDENT_TEST_UNREAD_INVENTORY")
	if scenario == "" {
		return
	}
	var childDeleted bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/organizations/"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters") && (scenario == "after child delete" && !childDeleted || strings.HasPrefix(scenario, "fileStores ")):
			if _, writeErr := w.Write([]byte(`{"clusters":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters") && scenario == "malformed":
			fmt.Println("CLUSTER INVENTORY 200")
			if _, writeErr := w.Write([]byte(`{"clusters":{}}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters") && scenario == "missing":
			fmt.Println("CLUSTER INVENTORY 200")
			if _, writeErr := w.Write([]byte(`{}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters") && scenario == "null":
			fmt.Println("CLUSTER INVENTORY 200")
			if _, writeErr := w.Write([]byte(`{"clusters":null}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters") && scenario == "unusable row":
			fmt.Println("CLUSTER INVENTORY 200")
			if _, writeErr := w.Write([]byte(`{"clusters":[{}]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters"):
			fmt.Println("CLUSTER INVENTORY 503")
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/instance-groups") && scenario == "after child delete" && !childDeleted:
			if _, writeErr := w.Write([]byte(`{"instanceGroups":[{"id":"child"}]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/compute/instance-groups/child"):
			childDeleted = true
			fmt.Println("CHILD DELETE")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/organizations/"):
			fmt.Println("PROJECT DELETE")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/organizations/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/instance-groups"):
			if _, writeErr := w.Write([]byte(`{"instanceGroups":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networking/vpcs"):
			if _, writeErr := w.Write([]byte(`{"vpcs":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networking/networks"):
			if _, writeErr := w.Write([]byte(`{"networks":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networking/security-groups"):
			if _, writeErr := w.Write([]byte(`{"securityGroups":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/file-stores") && scenario == "fileStores absent":
			if _, writeErr := w.Write([]byte(`{}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/file-stores") && scenario == "fileStores absent with total":
			if _, writeErr := w.Write([]byte(`{"totalCount":0}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/file-stores") && scenario == "fileStores absent with positive total":
			if _, writeErr := w.Write([]byte(`{"totalCount":3}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/file-stores") && scenario == "fileStores malformed":
			if _, writeErr := w.Write([]byte(`{"fileStores":{}}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/file-stores") && scenario == "fileStores null":
			if _, writeErr := w.Write([]byte(`{"fileStores":null}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/file-stores"):
			if _, writeErr := w.Write([]byte(`{"fileStores":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	oldEndpoint, oldRealAPI, oldToken := endpoint, realAPI, realToken
	defer func() { endpoint, realAPI, realToken = oldEndpoint, oldRealAPI, oldToken }()
	endpoint, realAPI = server.URL, true
	realToken.value, realToken.expires = "token", time.Now().Add(time.Hour)
	t.Setenv("TF_ACC", "1")
	t.Run("project owner", func(t *testing.T) { ownProject(t, "owner") })
}

// inProject is config with a provider block that puts it in project.
func inProject(project, config string) string {
	return fmt.Sprintf("\nprovider %q {\n  project = %q\n}\n", provider.ProviderTypeName, project) + config
}

// stepsInProject puts every step that has a configuration in project.
func stepsInProject(project string, steps []resource.TestStep) []resource.TestStep {
	for i := range steps {
		if steps[i].Config != "" {
			steps[i].Config = inProject(project, steps[i].Config)
		}
	}
	return steps
}

// Two projects, one network id in each, and every request has to reach the
// project its configuration names. The fake answers a request for another
// project exactly as for an object that does not exist, so a provider that
// sent the provider block's project, or either one of these, to both would
// read, list or rename the wrong network and fail here.
func TestAccScope_TheSameIDInTwoProjectsStaysApart(t *testing.T) {
	t.Parallel()
	const network = "acc-same-network"
	config := func(displayA string) string {
		return fmt.Sprintf(`
resource %[1]q "a" {
  id              = "acc-scope-a"
  organization_id = %[2]q
}

resource %[1]q "b" {
  id              = "acc-scope-b"
  organization_id = %[2]q
}

resource %[3]q "a" {
  id           = %[4]q
  project      = %[1]s.a.id
  display_name = %[5]q
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}

resource %[3]q "b" {
  id           = %[4]q
  project      = %[1]s.b.id
  display_name = "in b"
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}

data %[6]q "a" {
  project    = %[1]s.a.id
  depends_on = [%[3]s.a]
}

data %[6]q "b" {
  project    = %[1]s.b.id
  depends_on = [%[3]s.b]
}
`, projectType, accOrg, networkType, network, displayA, networksType)
	}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(networkType, networkPath),
			checkGone(projectType, projectPath),
		),
		Steps: []resource.TestStep{
			{
				Config: config("in a"),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(networkType+".a", "project", "acc-scope-a"),
					recordTestCheckResourceAttr(networkType+".a", "display_name", "in a"),
					recordTestCheckResourceAttr(networkType+".b", "project", "acc-scope-b"),
					recordTestCheckResourceAttr(networkType+".b", "display_name", "in b"),
					recordTestCheckResourceAttr("data."+networksType+".a", "networks.#", "1"),
					recordTestCheckResourceAttr("data."+networksType+".a", "networks.0.display_name", "in a"),
					recordTestCheckResourceAttr("data."+networksType+".b", "networks.#", "1"),
					recordTestCheckResourceAttr("data."+networksType+".b", "networks.0.display_name", "in b"),
				),
			},
			{Config: config("in a"), PlanOnly: true},
			{
				// The rename has to land in a and leave b alone.
				Config: config("renamed in a"),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(networkType+".a", "display_name", "renamed in a"),
					checkFakeDisplayName(networkType+".a", networkPath, "renamed in a"),
					checkFakeDisplayName(networkType+".b", networkPath, "in b"),
				),
			},
		},
	})
}

// The same for a cluster, the object most of the provider's project-scoped
// operations act on.
func TestAccScope_ClusterSameIDInTwoProjectsStaysApart(t *testing.T) {
	t.Parallel()
	const cluster = "acc-same-cluster"
	config := func(displayA string) string {
		return fmt.Sprintf(`
resource %[1]q "a" {
  id              = "acc-scope-cluster-a"
  organization_id = %[2]q
}

resource %[1]q "b" {
  id              = "acc-scope-cluster-b"
  organization_id = %[2]q
}

resource %[3]q "a" {
  id           = %[4]q
  project      = %[1]s.a.id
  cluster_type = %[5]q
  display_name = %[6]q
  node_pool = {
    "`+accWorkerPool+`" = { node_count = 1 }
  }
}

resource %[3]q "b" {
  id           = %[4]q
  project      = %[1]s.b.id
  cluster_type = %[5]q
  display_name = "in b"
  node_pool = {
    "`+accWorkerPool+`" = { node_count = 1 }
  }
}
`, projectType, accOrg, clusterType, cluster, clusterTypeRef, displayA)
	}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(clusterType, clusterPath),
			checkGone(projectType, projectPath),
		),
		Steps: []resource.TestStep{
			{
				Config: config("in a"),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterType+".a", "display_name", "in a"),
					recordTestCheckResourceAttr(clusterType+".b", "display_name", "in b"),
				),
			},
			{Config: config("in a"), PlanOnly: true},
			{
				Config: config("renamed in a"),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkFakeDisplayName(clusterType+".a", clusterPath, "renamed in a"),
					checkFakeDisplayName(clusterType+".b", clusterPath, "in b"),
				),
			},
		},
	})
}

// checkFakeDisplayName reads the object behind a resource straight from the
// fake, at the path its own project names.
func checkFakeDisplayName(addr string, pathOf func(map[string]string) string, want string) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		rs, ok := state.RootModule().Resources[addr]
		if !ok {
			return fmt.Errorf("%s is not in state", addr)
		}
		status, body, err := readFake(pathOf(rs.Primary.Attributes))
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("%s: the fake answered %d", addr, status)
		}
		var got struct {
			DisplayName string `json:"displayName"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			return err
		}
		if got.DisplayName != want {
			return fmt.Errorf("%s: the fake holds display name %q, want %q", addr, got.DisplayName, want)
		}
		return nil
	}
}

// An import into a project the provider block isn't set to, of a resource
// whose block sets that project, plans nothing and warns about nothing. The
// import can't see the block, so a warning there would fire whether the block
// sets the project or not. The plan warns when it doesn't.
func TestAccScope_AdoptIntoTheBlocksOwnProjectWarnsAboutNothing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-import-own-scope"
	project := ownProject(t, "acc-import-own-scope")
	addr := fileStoreType + ".test"
	c := newCLIRun(t)
	config := func(scope string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = %q
%s  share_type   = "general"
  capacity_gib = 512
}
`, fileStoreType, name, scope)
	}
	c.write(config(fmt.Sprintf("  project      = %q\n", project)))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("apply failed:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("the destroy failed:\n%s", out)
		}
	})
	if out, ok := c.run("state", "rm", addr); !ok {
		t.Fatalf("state rm failed:\n%s", out)
	}
	out, ok := c.run("import", addr, accRegion+"/"+project+"/"+name)
	if !ok {
		t.Fatalf("the import failed:\n%s", out)
	}
	// Only the warning every run through dev_overrides prints is allowed.
	if strings.Count(out, "Warning:") > strings.Count(out, "Warning: Provider development overrides") {
		t.Errorf("the import warned:\n%s", out)
	}
	if replan, ok := c.run("plan", "-detailed-exitcode"); !ok {
		t.Errorf("the plan after the import isn't empty:\n%s", replan)
	}
	c.write(config(""))
	out, _ = c.run("plan")
	mustSay(t, "the plan without the project", out, "Repeat the scope in the resource block",
		fmt.Sprintf(`project = %q`, project))
	c.write(config(fmt.Sprintf("  project      = %q\n", project)))
}
