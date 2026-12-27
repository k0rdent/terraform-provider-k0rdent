package acceptance

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// sshAccessConfig is an instance group with the SSH access block given,
// written inside `ssh_access = [ ... ]`.
func sshAccessConfig(name, users string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool = {
    "`+accWorkerPool+`" = { size = 1 }
  }
  ssh_access = [%s
  ]
}
`, instanceGroupType, name, clusterTypeRef, users)
}

// Written zoe first. The platform answers adam first, as a k0rdent API build
// from main was seen to, so a plan that compared the users in order would drift.
// sshZoeWO and sshAdamWO are the same users with their keys in sshKeysWO, as
// `ssh_public_keys_wo`.
const (
	sshZoeWO = `
    {
      username = "zoe"
      sudo     = "ALL=(ALL) NOPASSWD:ALL"
    },`
	sshAdamWO = `
    {
      username     = "adam"
      display_name = "Adam"
    },`
	sshKeysWO = `{
    zoe  = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILtyRynZeYirXq5ccQxlj1Yu9ZEKlIxD2TfRiRXiGlgB zed", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe"]
    adam = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe"]
  }`

	sshZoe = `
    {
      username        = "zoe"
      ssh_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILtyRynZeYirXq5ccQxlj1Yu9ZEKlIxD2TfRiRXiGlgB zed", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe"]
      sudo            = "ALL=(ALL) NOPASSWD:ALL"
    },`
	sshAdam = `
    {
      username        = "adam"
      ssh_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe"]
      display_name    = "Adam"
    },`
)

// The access is sent on create, read back without drift although the platform
// reorders it, and, being immutable, a change to it is a replacement the guard
// refuses until the configuration permits it.
func TestAccInstanceGroup_SSHAccess(t *testing.T) {
	t.Parallel()
	const name = "acc-ig-ssh"
	both := sshAccessConfig(name, sshZoe+sshAdam)
	zoeOnly := sshAccessConfig(name, sshZoe)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{
				// file() of a .pub file ends in a newline, and the platform
				// trims it, so the key would read back different.
				Config: sshAccessConfig(name, `
    {
      username        = "adam"
      ssh_public_keys = ["ssh-ed25519 abe\n"]
    },`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`no whitespace at either end`),
			},
			{
				Config: both,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(instanceGroupAddr, "state", "active"),
					recordTestCheckResourceAttr(instanceGroupAddr, "ssh_access.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(instanceGroupAddr, "ssh_access.*", map[string]string{
						"username":          "zoe",
						"ssh_public_keys.#": "2",
						"ssh_public_keys.0": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILtyRynZeYirXq5ccQxlj1Yu9ZEKlIxD2TfRiRXiGlgB zed",
						"ssh_public_keys.1": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe",
						"sudo":              "ALL=(ALL) NOPASSWD:ALL",
					}),
					resource.TestCheckTypeSetElemNestedAttrs(instanceGroupAddr, "ssh_access.*", map[string]string{
						"username":     "adam",
						"display_name": "Adam",
					}),
				),
			},
			{
				Config:           both,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
			{
				Config:      zoeOnly,
				PlanOnly:    true,
				ExpectError: refusal("ssh_access", "instance group"),
			},
			{
				Config:           permitReplace(t, zoeOnly, instanceGroupType),
				ConfigPlanChecks: expect(instanceGroupAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(instanceGroupAddr, "ssh_access.#", "1"),
			},
		},
	})
}

// A group being deleted reads back with no SSH users, because the platform
// releases them as the delete starts (a capture not in this repo). Live
// on dev.4 that stopped both a plan and a destroy with "Changing `ssh_access`
// would replace this instance group". Here the delete is started out of band,
// the way an interrupted destroy leaves it, then the configuration plans clean
// while the delete runs, and the test's own destroy, which refreshes first,
// waits it out.
func TestAccInstanceGroup_BeingDeletedPlansAndDestroysClean(t *testing.T) {
	t.Parallel()
	const name = "acc-ig-ssh-deleting"
	config := fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance fake-deletes-slowly"
  node_pool = {
    "`+accWorkerPool+`" = { size = 1 }
  }
  ssh_access = [%s
  ]
}
`, instanceGroupType, name, clusterTypeRef, sshAdam)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					status, _, err := callFake(http.MethodDelete, instanceGroupPath(map[string]string{
						"region": accRegion, "project": accProject, "id": name,
					}))
					if err != nil || status != http.StatusNoContent {
						t.Fatalf("starting the delete out of band: %d %v", status, err)
					}
				},
				Config:   config,
				PlanOnly: true,
			},
		},
	})
}

// A teardown that fails leaves the group `failed` with its users released.
// The configuration that made it plans only the update that every failed group
// gets, so a second destroy gets past its refresh. So does a configuration that
// drops `ssh_access`, which leaves the users as state holds them rather than
// replacing the group.
func TestAccInstanceGroup_WhoseTeardownFailedPlansWithoutReplacing(t *testing.T) {
	t.Parallel()
	const name = "acc-ig-ssh-teardown-failed"
	group := func(access string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance fake-teardown-fails"
  node_pool = {
    "`+accWorkerPool+`" = { size = 1 }
  }%s
}
`, instanceGroupType, name, clusterTypeRef, access)
	}
	withAccess := group(`
  ssh_access = [` + sshAdam + `
  ]`)
	path := instanceGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	// The plan before a refresh still has the group `active`.
	onlyUpdates := resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{readsAgainOnly(instanceGroupType + ".test")}}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{Config: withAccess},
			{
				PreConfig: func() {
					status, _, err := callFake(http.MethodDelete, path)
					if err != nil || status != http.StatusNoContent {
						t.Fatalf("starting the delete out of band: %d %v", status, err)
					}
					for range 10 {
						status, body, err := callFake(http.MethodGet, path)
						if err != nil || status != http.StatusOK {
							t.Fatalf("reading the group: %d %v", status, err)
						}
						if strings.Contains(string(body), `"state":"failed"`) {
							return
						}
					}
					t.Fatal("the teardown never failed")
				},
				Config:             withAccess,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
				ConfigPlanChecks:   onlyUpdates,
			},
			{
				Config:             group(""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
				ConfigPlanChecks:   onlyUpdates,
			},
		},
	})
}

// readsAgainOnly is an update in place that changes no value and leaves only
// `state` open, which is what a failed object gets.
type readsAgainOnly string

func (address readsAgainOnly) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	for _, change := range req.Plan.ResourceChanges {
		if change.Address != string(address) {
			continue
		}
		before, wasObject := change.Change.Before.(map[string]any)
		after, isObject := change.Change.After.(map[string]any)
		open, hasOpen := change.Change.AfterUnknown.(map[string]any)
		if !change.Change.Actions.Update() || !wasObject || !isObject || !hasOpen || open["state"] != true {
			resp.Error = fmt.Errorf("%s plans %v with %v unknown", address, change.Change.Actions, change.Change.AfterUnknown)
			return
		}
		for name, value := range before {
			if name != "state" && !reflect.DeepEqual(value, after[name]) {
				resp.Error = fmt.Errorf("%s plans %s from %v to %v", address, name, value, after[name])
				return
			}
		}
		return
	}
	resp.Error = fmt.Errorf("the plan has no change of %s", address)
}
