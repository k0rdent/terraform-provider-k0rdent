package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/config"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// CheckDestroy helpers.
//
// Terraform removes the state entry whether or not Delete reached the platform,
// so a Delete that quietly returned looks like a clean destroy. These read the
// object back. The framework calls them after the final destroy, with the state
// as it was just before, which is why the ids are still there.
//
// The VPC binding resource is the reason this matters more than usual: its
// destroy is a write, not a delete, so "the object is gone" is the wrong
// question and checkVPCCarriesOnlyDefault asks the right one.

// checkGone asserts that every resource of a type has stopped resolving, and
// that there was at least one. A check that matched nothing passes against any
// destroy, so a typo in the type or a step that dropped the resource before the
// end would make it vacuous.
//
// pathOf builds the read path from the resource's attributes, because each
// resource sits under a different parent and the state is the only place the
// parent's id survives the destroy.
//
// It asks the fake's store, not the API. Once a test's project is destroyed
// the API answers the gateway's 403 for everything that was in it, deleted or
// left behind, as v1.3.0-dev.4 does. The store still answers 200 for an object
// left behind, so the check is no looser.
func checkGone(resourceType string, pathOf func(attrs map[string]string) string) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		matched := 0
		for name, rs := range state.RootModule().Resources {
			// A data source is not destroyed.
			if rs.Type != resourceType || strings.HasPrefix(name, "data.") {
				continue
			}
			matched++
			status, _, err := readFakeStore(pathOf(rs.Primary.Attributes))
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if status != http.StatusNotFound {
				return fmt.Errorf("%s still resolves: the fake answered %d, wanted 404. "+
					"Terraform dropped the state entry, so this would have looked like a "+
					"clean destroy", name, status)
			}
		}
		if matched == 0 {
			return fmt.Errorf("no %s was in the state the destroy started from, so this "+
				"checked nothing", resourceType)
		}
		return nil
	}
}

// checkVPCCarriesOnlyDefault asserts a VPC is back on its platform-managed
// DEFAULT group, with none of the tenant's own still attached.
//
// This is the assertion behind the warning on a VPC-binding destroy plan.
// That destroy is a write, not a delete, so "the object is gone"
// is the wrong question: the right one is whether the filter it was managing
// reverted, and it is asked at a step where the VPC's owning cluster is still
// standing. After a full destroy the VPC has gone with its owner and there is
// nothing left to read.
func checkVPCCarriesOnlyDefault(project, vpc string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		status, body, err := readFake(vpcAPIPath(project, vpc))
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("reading %s answered %d, so the reset cannot be checked", vpc, status)
		}

		var read struct {
			SecurityGroups []string `json:"securityGroups"`
		}
		if err = json.Unmarshal(body, &read); err != nil {
			return err
		}
		def, err := defaultGroupOf(project, vpc)
		if err != nil {
			return err
		}
		if len(read.SecurityGroups) != 1 || read.SecurityGroups[0] != def {
			return fmt.Errorf("%s carries %v, wanted only its default group, %s. The tenant's "+
				"groups are still enforced on a VPC Terraform has stopped tracking",
				vpc, read.SecurityGroups, def)
		}
		return nil
	}
}

// defaultGroupOf finds a VPC's default security group the way the contract
// identifies one: the group whose ownerKind is `vpc` and whose ownerId is the
// VPC's uid. Its id is random, so a test can't write it out.
func defaultGroupOf(project, vpc string) (string, error) {
	uid, err := vpcUID(project, vpc)
	if err != nil {
		return "", err
	}
	status, body, err := readFake("/v1/regions/us-texas-1/projects/" + project + "/networking/security-groups?limit=500")
	if err != nil {
		return "", err
	}
	var list struct {
		SecurityGroups []struct {
			ID        string `json:"id"`
			OwnerKind string `json:"ownerKind"`
			OwnerID   string `json:"ownerId"`
		} `json:"securityGroups"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &list) != nil {
		return "", fmt.Errorf("listing the security groups answered %d", status)
	}
	var found []string
	for _, g := range list.SecurityGroups {
		if g.OwnerKind == "vpc" && g.OwnerID == uid {
			found = append(found, g.ID)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%s owns %d default groups, %v, wanted one", vpc, len(found), found)
	}
	return found[0], nil
}

// vpcAPIPath is where the fake serves vpc in project.
func vpcAPIPath(project, vpc string) string {
	return "/v1/regions/us-texas-1/projects/" + project + "/networking/vpcs/" + vpc
}

// ownedVPC is the id of the VPC an owner's workflow made, which the platform
// generates and links to the owner only by uid, so no test can spell it. kind
// is `cluster` or `instance_group`. It asks the fake's harness, which moves no
// row a step.
func ownedVPC(project, kind, owner string) (string, error) {
	path := "/_harness/regions/us-texas-1/projects/" + project + "/owners/" + kind + "/" + owner + "/vpc"
	status, body, err := getFake(path, fakeOwnerToken)
	if err != nil {
		return "", err
	}
	var v struct {
		ID string `json:"id"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &v) != nil || v.ID == "" {
		return "", fmt.Errorf("%s %s in %s owns no VPC: %d %s", kind, owner, project, status, body)
	}
	return v.ID, nil
}

// clusterVPC is ownedVPC for a cluster, failing the test when there is none.
func clusterVPC(t *testing.T, project, cluster string) string {
	t.Helper()
	id, err := ownedVPC(project, "cluster", cluster)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// vpcNetwork finds the network and subnet a VPC's workflow made in project
// from the networks the API lists: the network attaching to the VPC with its
// schema entry, and the subnet in it. Their ids are generated apart from the
// VPC's, so nothing can derive them.
func vpcNetwork(t *testing.T, project, vpc string) (network, subnet string) {
	t.Helper()
	// A network names the VPC it attaches to by the VPC's ufoCrName.
	status, body, err := readFake("/v1/regions/us-texas-1/projects/" + project + "/networking/vpcs/" + vpc)
	var v struct {
		UfoCrName string `json:"ufoCrName"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &v) != nil || v.UfoCrName == "" {
		t.Fatalf("reading VPC %s in %s: %d %v %s", vpc, project, status, err, body)
	}
	path := "/v1/regions/us-texas-1/projects/" + project + "/networking/networks?pageSize=500"
	for {
		network, subnet, next := vpcNetworkPage(t, path, v.UfoCrName)
		if network != "" {
			return network, subnet
		}
		if next == "" {
			t.Fatalf("VPC %s has no network and subnet from its workflow in %s", vpc, project)
		}
		path = "/v1/regions/us-texas-1/projects/" + project + "/networking/networks?pageSize=500&pageToken=" + url.QueryEscape(next)
	}
}

// vpcNetworkPage looks for the network attaching to the VPC whose ufoCrName
// is crName in one page of networks, and answers the next page's token.
func vpcNetworkPage(t *testing.T, path, crName string) (network, subnet, next string) {
	t.Helper()
	status, body, err := readFake(path)
	var list struct {
		NextPageToken string `json:"nextPageToken"`
		Networks      []struct {
			ID            string `json:"id"`
			VPC           string `json:"vpc"`
			SchemaEntryID string `json:"schemaEntryId"`
			Subnets       []struct {
				ID            string `json:"id"`
				SchemaEntryID string `json:"schemaEntryId"`
			} `json:"subnets"`
		} `json:"networks"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &list) != nil {
		t.Fatalf("listing %s: %d %v %s", path, status, err, body)
	}
	for _, n := range list.Networks {
		if n.SchemaEntryID != "cluster-net" || n.VPC != crName {
			continue
		}
		for _, sub := range n.Subnets {
			if sub.SchemaEntryID == "cluster-subnet" {
				return n.ID, sub.ID, ""
			}
		}
	}
	return "", "", list.NextPageToken
}

// withVPCOf runs the checks check builds for the VPC the resource at addr
// names in its `vpc` attribute, as a cluster or an instance group reports
// the one its workflow made. The id is generated, so a check can't spell it.
func withVPCOf(addr string, check func(vpc string) resource.TestCheckFunc) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[addr]
		if !ok {
			return fmt.Errorf("%s is not in state", addr)
		}
		vpc := rs.Primary.Attributes["vpc"]
		if vpc == "" {
			return fmt.Errorf("%s names no VPC", addr)
		}
		return check(vpc)(s)
	}
}

// lateConfig is a step's configuration written when the step runs, for one
// that has to spell the generated id of cluster's VPC in project, such as an
// import block's id. The harness reads every step's configuration once before
// the first step runs, when there is no VPC yet, and build gets
// "vpc-not-made-yet" then.
func lateConfig(t *testing.T, project, cluster string, build func(vpc string) string) func(config.TestStepConfigRequest) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "late.tf")
	return func(config.TestStepConfigRequest) string {
		vpc, err := ownedVPC(project, "cluster", cluster)
		if err != nil {
			vpc = "vpc-not-made-yet"
		}
		if err := os.WriteFile(path, []byte(build(vpc)), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
}

// vpcUID reads a VPC's uid, which no data source reports.
func vpcUID(project, vpc string) (string, error) {
	status, body, err := readFake(vpcAPIPath(project, vpc))
	if err != nil {
		return "", err
	}
	var v struct {
		UID string `json:"uid"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &v) != nil || v.UID == "" {
		return "", fmt.Errorf("reading %s answered %d with no uid", vpc, status)
	}
	return v.UID, nil
}

// isUIDOf checks an attribute is a VPC's uid.
func isUIDOf(project, vpc string) func(string) error {
	return func(value string) error {
		uid, err := vpcUID(project, vpc)
		if err != nil {
			return err
		}
		if value != uid {
			return fmt.Errorf("got %q, wanted %s's uid, %s", value, vpc, uid)
		}
		return nil
	}
}

// isDefaultGroupOf checks an attribute names a VPC's default group.
func isDefaultGroupOf(project, vpc string) func(string) error {
	return func(value string) error {
		def, err := defaultGroupOf(project, vpc)
		if err != nil {
			return err
		}
		if value != def {
			return fmt.Errorf("got %q, wanted %s's default group, %s", value, vpc, def)
		}
		return nil
	}
}

func readFake(path string) (int, []byte, error) {
	token, err := mintFakeToken()
	if err != nil {
		return 0, nil, err
	}
	return getFake(path, token)
}

// readFakeStore reads an API path from the fake's own store, past the bearer
// check and the gateway, with the owner token.
func readFakeStore(path string) (int, []byte, error) {
	return getFake("/_harness/store"+path, fakeOwnerToken)
}

func getFake(path, bearer string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)

	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body := make([]byte, 0, 512)
	buf := make([]byte, 512)
	for {
		n, rerr := resp.Body.Read(buf)
		body = append(body, buf[:n]...)
		if rerr != nil {
			break
		}
	}
	return resp.StatusCode, body, nil
}

// The path builders. One per resource, kept together so the scope order each
// one needs is visible side by side.
func networkPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks/%s",
		a["region"], a["project"], a["id"])
}

func subnetPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks/%s/subnets/%s",
		a["region"], a["project"], a["network"], a["id"])
}

func securityGroupPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/networking/security-groups/%s",
		a["region"], a["project"], a["id"])
}

func peeringPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/networking/vpcs/%s/peerings/%s",
		a["region"], a["project"], a["vpc"], a["id"])
}

func clusterPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/compute/clusters/%s",
		a["region"], a["project"], a["id"])
}

func instanceGroupPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/compute/instance-groups/%s",
		a["region"], a["project"], a["id"])
}

// A project is not addressed by region and project, so its path is built from
// the organization instead.
func projectPath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/global/organizations/%s/projects/%s",
		a["organization_id"], a["id"])
}

func fileStorePath(a map[string]string) string {
	return fmt.Sprintf("/v1/regions/%s/projects/%s/storage/file-stores/%s",
		a["region"], a["project"], a["id"])
}

// A check that finds nothing to check has to fail too, or a CheckDestroy naming
// the wrong type passes every destroy. It needs no fake, because it fails before
// reading anything.
func TestCheckGoneFailsWhenItMatchesNothing(t *testing.T) {
	t.Parallel()

	empty := &terraform.State{Modules: []*terraform.ModuleState{{
		Path:      []string{"root"},
		Resources: map[string]*terraform.ResourceState{},
	}}}
	if err := checkGone(networkType, networkPath)(empty); err == nil {
		t.Fatal("checkGone passed against a state with no network in it")
	}
}

// A destroy that leaves the object behind has to fail this, or none of the
// above is worth having. Proved by pointing the check at a live object.
func TestCheckGoneFailsOnSomethingStillThere(t *testing.T) {
	t.Parallel()
	const name = "acc-checkdestroy-proof"

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: evpnConfig(name, "acceptance"),
			Check: func(state *terraform.State) error {
				// The network exists at this point, so the check must object.
				err := checkGone(networkType, networkPath)(state)
				if err == nil {
					return fmt.Errorf("checkGone passed against a network that is still there, " +
						"so it would pass against a destroy that did nothing")
				}
				return nil
			},
		}},
	})
}
