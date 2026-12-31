package acceptance

import (
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// clusterSSHConfig is a cluster with the SSH access block given, written
// inside `ssh_access = [ ... ]`.
func clusterSSHConfig(name, users string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  ssh_access = [%s
  ]
}
`, clusterType, name, clusterTypeRef, users)
}

// The users go on the create, and the refresh after it reads them back from
// the platform, which answers adam first, without a change. Immutable, a
// change to them is a replacement the guard refuses until the configuration
// permits it, and the replacement carries the new users.
func TestAccCluster_SSHAccess(t *testing.T) {
	t.Parallel()
	const name = "acc-cluster-ssh"
	both := clusterSSHConfig(name, sshZoe+sshAdam)
	zoeOnly := clusterSSHConfig(name, sshZoe)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: both,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "ssh_access.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(clusterAddr, "ssh_access.*", map[string]string{
						"username":          "zoe",
						"ssh_public_keys.#": "2",
						"ssh_public_keys.0": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILtyRynZeYirXq5ccQxlj1Yu9ZEKlIxD2TfRiRXiGlgB zed",
						"ssh_public_keys.1": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe",
						"sudo":              "ALL=(ALL) NOPASSWD:ALL",
					}),
					resource.TestCheckTypeSetElemNestedAttrs(clusterAddr, "ssh_access.*", map[string]string{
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
				ExpectError: refusal("ssh_access", "cluster"),
			},
			{
				Config:           permitReplace(t, zoeOnly, clusterType),
				ConfigPlanChecks: expect(clusterAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(clusterAddr, "ssh_access.#", "1"),
			},
			{
				Config:           permitReplace(t, zoeOnly, clusterType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
		},
	})
}

// A teardown that fails leaves the cluster `failed` with its SSH users
// released and its node pools kept, as API v1.3.0 does. The
// configuration that made it plans the update that waits for a `failed`
// cluster, not a replacement, so the refresh that `terraform destroy` plans
// first gets past the replacement guard, and the destroy that ends the test
// succeeds. A configuration that drops `ssh_access`, and keeps the cluster
// with `on_failed = "keep"`, leaves the users as state holds them.
func TestAccCluster_WhoseTeardownFailedStillDestroys(t *testing.T) {
	t.Parallel()
	const name = "acc-cluster-teardown-failed"
	cluster := func(extra string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance fake-teardown-fails"%s
}
`, clusterType, name, clusterTypeRef, extra)
	}
	withAccess := cluster(`
  ssh_access = [` + sshAdam + `
  ]`)
	path := clusterPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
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
							t.Fatalf("reading the cluster: %d %v", status, err)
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
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(clusterAddr, plancheck.ResourceActionUpdate),
				}},
			},
			{
				Config:           cluster("\n  on_failed    = \"keep\""),
				ConfigPlanChecks: expect(clusterAddr, plancheck.ResourceActionUpdate),
				Check:            recordTestCheckResourceAttr(clusterAddr, "ssh_access.#", "1"),
			},
		},
	})
}

// A destroy the platform ends without deleting the cluster says what to do in
// order: destroy again, then stop managing it with a removed block. The second
// destroy, which the test ends with, succeeds.
func TestAccCluster_DestroyThePlatformEndedSaysWhatNext(t *testing.T) {
	t.Parallel()
	const name = "acc-cluster-destroy-refused"
	config := fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance fake-teardown-fails"
}
`, clusterType, name, clusterTypeRef)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: config},
			{
				Config:      config,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`(?s)run .terraform destroy. again.*removed \{.*destroy = false`),
			},
		},
	})
}

// A cluster whose teardown failed warns at plan that the platform reports no
// SSH users on it, through the real CLI, and not that it reports no node
// pools: API v1.3.0 keeps those until the delete settles `deleted`. The
// warning's replacement names `allow_replace`, and taking it out again
// afterwards.
func TestAccCluster_FailedTeardownsWarningsGiveTheReplacement(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-cluster-teardown-advice"
	c := newCLIRun(t)
	c.write(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance fake-teardown-fails"
  ssh_access = [`+sshAdam+`
  ]
}
`, clusterType, name, clusterTypeRef))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the create failed:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("the destroy failed:\n%s", out)
		}
	})
	path := clusterPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
	if status, _, err := callFake(http.MethodDelete, path); err != nil || status != http.StatusNoContent {
		t.Fatalf("starting the delete out of band: %d %v", status, err)
	}
	for i := 0; ; i++ {
		status, body, err := callFake(http.MethodGet, path)
		if err != nil || status != http.StatusOK {
			t.Fatalf("reading the cluster: %d %v", status, err)
		}
		if strings.Contains(string(body), `"state":"failed"`) {
			break
		}
		if i == 10 {
			t.Fatal("the teardown never failed")
		}
	}

	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan failed:\n%s", out)
	}
	mustSay(t, "the plan", out, "The platform reports no SSH users on this failed cluster")
	mustNotSay(t, "the plan", out, "The platform reports no node pools on this failed cluster")
	const advice = "set `allow_replace = true`, replace it with `terraform apply -replace='<address>'`, then remove `allow_replace`"
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if n := strings.Count(flat, advice); n != 1 {
		t.Errorf("the plan says %q %d times, want once:\n%s", advice, n, out)
	}
}
