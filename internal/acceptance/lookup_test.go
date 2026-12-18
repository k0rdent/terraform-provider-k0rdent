package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// The two values the hardcoded values guide listed until a data source read
// them: the organization a first project goes in, and a member machine's
// interface on a file store grant. Each test takes the value from the data
// source and hands it to the resource that used to need it as a literal.

var (
	organizationsType = provider.ResourceName("organizations")
	organizationType  = provider.ResourceName("organization")
	instancesType     = provider.ResourceName("instances")
	instanceType      = provider.ResourceName("instance")
)

// `org-empty` holds no project, so `projects` cannot report it. The list
// does, at one row a page, and the project goes in it by the id read there.
func TestAccLookup_OrganizationGiveTheFirstProjectItsOrganization(t *testing.T) {
	fakeOnly(t, "it reads the empty organization the fake seeds")
	t.Parallel()
	const id = "acc-first-project"
	list, one := "data."+organizationsType+".all", "data."+organizationType+".empty"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(projectType, projectPath),
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "all" {}

data %q "empty" {
  id = [for o in data.%s.all.organizations : o.id if o.display_name == "empty"][0]
}

resource %q "test" {
  id              = %q
  organization_id = data.%s.empty.id
}
`, organizationsType, organizationType, organizationsType, projectType, id, organizationType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(list, "ids.#", "2"),
				recordTestCheckResourceAttr(list, "ids.0", "org-demo"),
				recordTestCheckResourceAttr(list, "ids.1", "org-empty"),
				recordTestCheckResourceAttr(list, "organizations.1.status", "active"),
				recordTestCheckResourceAttr(one, "status", "active"),
				recordTestCheckResourceAttr(one, "self_link", "/v1/regions/global/organizations/org-empty"),
				recordTestCheckResourceAttr(projectAddr, "organization_id", "org-empty"),
			),
		}},
	})
}

// A filter on status reaches the platform: nothing in the fake is suspended.
func TestOrganizationStatusFilterSkipsBeforeRealQuery(t *testing.T) {
	t.Setenv("WALKTHROUGH_API_ONLY", "1")
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/v1/regions/global/auth/token" {
			if _, writeErr := w.Write([]byte(`{"access_token":"stand-in","expires_in":3600}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	terraformBin := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if terraformBin == "" {
		var err error
		terraformBin, err = exec.LookPath("terraform")
		if err != nil {
			skipTest(t, "the real-mode harness needs Terraform")
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAccLookup_OrganizationFilterOnStatus$", "-test.v") //nolint:gosec // this test's own binary
	cmd.Env = append(realStandInEnv(),
		"TF_ACC=1",
		"TF_ACC_TERRAFORM_PATH="+terraformBin,
		realConfirm+"="+strings.TrimPrefix(server.URL, "http://"),
		provider.EnvVar("ENDPOINT")+"="+server.URL,
		provider.EnvVar("REGION")+"=region",
		provider.EnvVar("PROJECT")+"=project",
		provider.EnvVar("CLIENT_ID")+"=stand-in",
		provider.EnvVar("CLIENT_SECRET")+"=stand-in",
		realClusterType+"=cluster-type",
		realWorkerPool+"=workers",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real-mode organization filter run failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "fake only: the fake has no suspended organizations") {
		t.Fatalf("real-mode run did not report the inventory skip:\n%s", out)
	}
	if requests != 0 {
		t.Errorf("real-mode skip sent %d query request(s)", requests)
	}
}

func TestAccLookup_OrganizationFilterOnStatus(t *testing.T) {
	fakeOnly(t, "the fake has no suspended organizations")
	t.Parallel()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "suspended" {
  status = "suspended"
}
`, organizationsType),
			Check: recordTestCheckResourceAttr("data."+organizationsType+".suspended", "ids.#", "0"),
		}},
	})
}

// The other half of the test below: a literal that names no member's
// interface is refused, so that test's pass rests on the value it read.
func TestAccLookup_FileStoreGrantNarrowedToNoMemberIsRefused(t *testing.T) {
	t.Parallel()
	const group = "acc-narrowed-literal"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		// The store is refused, so only the group reaches state.
		CheckDestroy: checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{{
			Config: instanceGroupConfig(group, 1) + fmt.Sprintf(`
resource %q "test" {
  id           = "acc-narrowed-literal-store"
  share_type   = "general"
  capacity_gib = 512

  consumers = {
    (%s.test.id) = {
      type    = "instanceGroup"
      network = { type = "ethernet", mac_address = "02:00:00:00:00:00" }
    }
  }
}
`, fileStoreType, instanceGroupType),
			ExpectError: regexp.MustCompile(`matches no interface`),
		}},
	})
}

// The MAC address a grant narrows to comes from the instances the group holds,
// and the grant resolves to that one host's address. The fake refuses a
// narrowed selector that matches no member's interface, as the contract says
// the platform does, so a value that did not come from the group fails here.
func TestAccLookup_FileStoreGrantInstancesNarrowAFileStoreGrant(t *testing.T) {
	t.Parallel()
	const group, store = "acc-narrowed", "acc-narrowed-store"
	list, one := "data."+instancesType+".group", "data."+instanceType+".first"
	status := "consumer_status." + group + "."

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(fileStoreType, fileStorePath),
		Steps: []resource.TestStep{{
			Config: instanceGroupConfig(group, 2) + fmt.Sprintf(`
data %q "group" {
  instance_group = %s.test.id
  depends_on     = [%s.test]
}

data %q "first" {
  id = data.%s.group.ids[0]
}

locals {
  first_mac = [for nic in data.%s.first.network_interfaces : nic.mac_address if nic.type == "ethernet"][0]
}

resource %q "test" {
  id           = %q
  share_type   = "general"
  capacity_gib = 512

  consumers = {
    (%s.test.id) = {
      type    = "instanceGroup"
      network = { type = "ethernet", mac_address = local.first_mac }
    }
  }
}
`, instancesType, instanceGroupType, instanceGroupType,
				instanceType, instancesType,
				instanceType,
				fileStoreType, store, instanceGroupType),
			Check: resource.ComposeAggregateTestCheckFunc(
				// Two workers, and the control-plane host the platform adds.
				recordTestCheckResourceAttr(list, "instances.#", "3"),
				recordTestCheckResourceAttr(list, "instances.0.instance_group", group),
				recordTestCheckResourceAttr(list, "instances.0.state", "running"),
				recordTestCheckResourceAttr(list, "instances.0.network_interfaces.#", "2"),
				recordTestCheckResourceAttr(list, "instances.0.network_interfaces.0.type", "ethernet"),
				recordTestCheckResourceAttrSet(list, "instances.0.network_interfaces.0.mac_address"),
				resource.TestCheckNoResourceAttr(list, "instances.0.network_interfaces.0.guid"),
				recordTestCheckResourceAttr(list, "instances.0.network_interfaces.1.type", "infiniband"),
				recordTestCheckResourceAttrSet(list, "instances.0.network_interfaces.1.guid"),
				recordTestCheckResourceAttrPair(one, "id", list, "instances.0.id"),
				recordTestCheckResourceAttrPair(one, "network_interfaces.0.mac_address",
					list, "instances.0.network_interfaces.0.mac_address"),
				recordTestCheckResourceAttrPair(fileStoreAddr, "consumers."+group+".network.mac_address",
					one, "network_interfaces.0.mac_address"),
				recordTestCheckResourceAttr(fileStoreAddr, status+"state", "active"),
				recordTestCheckResourceAttr(fileStoreAddr, status+"resolved_addresses.#", "1"),
				recordTestCheckResourceAttrPair(fileStoreAddr, status+"resolved_addresses.0",
					one, "network_interfaces.0.ip_addresses.0"),
			),
		}},
	})
}
