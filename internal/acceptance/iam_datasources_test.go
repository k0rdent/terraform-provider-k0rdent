package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccIAM_RolesFilterByScopeAndName(t *testing.T) {
	fakeOnly(t, "it checks the roles in the fake's catalog")
	t.Parallel()
	kind := provider.ResourceName("roles")
	addr := "data." + kind + ".selected"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "selected" {
  organization_id    = %q
  scope              = "project"
  display_name_regex = "^(Compute|IAM) "
}
`, kind, accOrg),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(addr, "ids.#", "3"),
				resource.TestCheckResourceAttr(addr, "ids.0", "compute-admin"),
				resource.TestCheckResourceAttr(addr, "ids.1", "compute-member"),
				resource.TestCheckResourceAttr(addr, "ids.2", "compute-viewer"),
				resource.TestCheckResourceAttr(addr, "roles.2.id", "compute-viewer"),
				resource.TestCheckResourceAttr(addr, "roles.2.display_name", "Compute Viewer"),
				resource.TestCheckResourceAttr(addr, "roles.2.scopes.2", "project"),
				resource.TestCheckResourceAttrSet(addr, "roles.2.permissions.0"),
			),
		}},
	})
}

func seedIAMAccount(t *testing.T, id, display, scope, parent string) string {
	t.Helper()
	collection := "/v1/regions/global/organizations/" + accOrg + "/iam/service-accounts"
	if err := postFake(collection, fmt.Sprintf(
		`{"id":%q,"displayName":%q,"scope":%q,"scopeId":%q,"roles":["compute-viewer"]}`,
		id, display, scope, parent)); err != nil {
		t.Fatal(err)
	}
	path := collection + "/" + id
	t.Cleanup(func() {
		if status, body, err := callFake(http.MethodDelete, path); err != nil || status != http.StatusNoContent {
			t.Errorf("delete fixture %s answered %d: %v %s", id, status, err, body)
		}
	})
	return path
}

func TestAccIAM_ServiceAccountRefreshReportsDisabled(t *testing.T) {
	fakeOnly(t, "it disables an account provisioned outside Terraform")
	t.Parallel()
	const id = "sa-acc-refresh"
	kind := provider.ResourceName("service_account")
	addr := "data." + kind + ".pipeline"
	config := fmt.Sprintf(`
data %q "pipeline" {
  organization_id = %q
  id              = %q
}
`, kind, accOrg, id)
	var path string
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		PreCheck: func() {
			path = seedIAMAccount(t, id, "Refresh account", "project", accProject)
		},
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "client_id", id+"@"+accProject+".iam"),
					resource.TestCheckResourceAttr(addr, "scope", "project"),
					resource.TestCheckResourceAttr(addr, "scope_id", accProject),
					resource.TestCheckTypeSetElemAttr(addr, "roles.*", "compute-viewer"),
					resource.TestCheckResourceAttr(addr, "status", "active"),
				),
			},
			{
				PreConfig: func() {
					if err := patchFake(path, `{"status":"disabled"}`); err != nil {
						t.Fatal(err)
					}
				},
				Config: config,
				Check:  resource.TestCheckResourceAttr(addr, "status", "disabled"),
			},
		},
	})
}

func TestAccIAM_ServiceAccountsDiscoverProjectScopes(t *testing.T) { //nolint:paralleltest // lists the shared organization's projects across pages
	fakeOnly(t, "it discovers accounts seeded in separate scopes")
	const orgAccount, projectAccount = "sa-acc-discovery-org", "sa-acc-discovery-project"
	kind := provider.ResourceName("service_accounts")
	addr := "data." + kind + ".discovered"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		PreCheck: func() {
			seedIAMAccount(t, orgAccount, "Acceptance discovery org", "organization", accOrg)
			seedIAMAccount(t, projectAccount, "Acceptance discovery project", "project", accProject)
		},
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "discovered" {
  organization_id    = %q
  display_name_regex = "^Acceptance discovery "
  status             = "active"
}
`, kind, accOrg),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(addr, "service_accounts.#", "2"),
				resource.TestCheckResourceAttr(addr, "service_accounts.0.id", orgAccount),
				resource.TestCheckResourceAttr(addr, "service_accounts.0.scope_id", accOrg),
				resource.TestCheckResourceAttr(addr, "service_accounts.1.id", projectAccount),
				resource.TestCheckResourceAttr(addr, "service_accounts.1.scope_id", accProject),
			),
		}},
	})
}

func TestAccIAM_CredentialDiscoveryFiltersByStatus(t *testing.T) {
	fakeOnly(t, "it issues a credential outside Terraform")
	t.Parallel()
	const id = "sa-acc-credential-list"
	project := ownProject(t, "acc-iam-credential-list")
	kind := provider.ResourceName("service_account_credentials")
	direct, expired := "data."+kind+".direct", "data."+kind+".expired"
	var issued struct {
		ID        string `json:"id"`
		ExpiresAt string `json:"expiresAt"`
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		PreCheck: func() {
			path := seedIAMAccount(t, id, "Credential listing account", "project", project)
			expiry := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			status, body := sendFake(t, http.MethodPost, path+"/credentials", fmt.Sprintf(`{"expiresAt":%q}`, expiry))
			if status != http.StatusCreated {
				t.Fatalf("issuing fixture credential answered %d", status)
			}
			if err := json.Unmarshal(body, &issued); err != nil || issued.ID == "" || issued.ExpiresAt != expiry {
				t.Fatalf("invalid credential fixture identity or expiry: %v", err)
			}
		},
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %[1]q "direct" {
  organization_id    = %[2]q
  service_account_id = %[3]q
}

data %[1]q "expired" {
  organization_id = %[2]q
  scope           = "project"
  scope_id        = %[4]q
  status          = "expired"
}
`, kind, accOrg, id, project),
			Check: func(s *terraform.State) error {
				return resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(direct, "issued.#", "1"),
					resource.TestCheckResourceAttr(direct, "issued.0.id", issued.ID),
					resource.TestCheckResourceAttr(direct, "issued.0.service_account_id", id),
					resource.TestCheckResourceAttr(direct, "issued.0.expires_at", issued.ExpiresAt),
					resource.TestCheckResourceAttr(direct, "issued.0.status", "active"),
					resource.TestCheckResourceAttr(expired, "issued.#", "0"),
				)(s)
			},
		}},
	})
}

func TestAccIAM_CredentialsOfAMissingAccountFailAtPlan(t *testing.T) {
	fakeOnly(t, "it looks up a missing account in the fake's organization")
	t.Parallel()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "missing" {
  organization_id    = %q
  service_account_id = "sa-acc-missing"
}
`, provider.ResourceName("service_account_credentials"), accOrg),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)No service account "sa-acc-missing" in\s+organization "org-demo"`),
		}},
	})
}
