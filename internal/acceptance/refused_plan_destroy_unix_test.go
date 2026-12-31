//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// refusedPlan is an edit that the plan refuses, so `terraform destroy` stops
// on it too. Its error has to name a command that still destroys.
type refusedPlan struct {
	name, before, after, summary string
	// gone are the API paths of the objects that the command has to delete.
	gone []string
}

var destroyWithoutRefresh = regexp.MustCompile("[Rr]un `terraform (destroy -refresh=false)`")

// printedDestroy returns the arguments of the destroy command that the error
// with this summary prints. Another error in out doesn't count.
func printedDestroy(t *testing.T, out, summary string) []string {
	t.Helper()
	for _, text := range strings.Split(out, "Error: ")[1:] {
		text = strings.Join(strings.Fields(strings.ReplaceAll(text, "│", " ")), " ")
		if !strings.HasPrefix(text, summary) {
			continue
		}
		command := destroyWithoutRefresh.FindStringSubmatch(text)
		if command == nil {
			t.Errorf("the error %q names no command that destroys:\n%s", summary, out)
			return nil
		}
		return strings.Fields(command[1])
	}
	t.Errorf("no error %q:\n%s", summary, out)
	return nil
}

func upstream(version string) string {
	return fmt.Sprintf("\nresource \"terraform_data\" \"up\" {\n  triggers_replace = %q\n}\n", version)
}

func dependentNetwork(label, id, more string) string {
	return fmt.Sprintf(`
resource %q %q {
  id = %q
  evpn = {
    service_type = "l3vpn"
  }
  %s
  depends_on = [terraform_data.up]
}
`, networkType, label, id, more)
}

func followRefusedPlan(t *testing.T, tc refusedPlan) {
	t.Helper()
	other := newCLIRun(t)
	other.write(dependentNetwork("other", tc.name+"-other", "") + upstream("1"))
	other.must("apply", "-auto-approve")
	c := newCLIRun(t)
	c.write(tc.before + upstream("1"))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() {
		c.run("destroy", "-auto-approve", "-refresh=false")
		other.must("destroy", "-auto-approve")
	})
	held := c.must("state", "pull")

	c.write(tc.after + upstream("2"))
	if out, code := c.runCode("plan"); code != 1 {
		t.Fatalf("the plan exited %d, want 1:\n%s", code, out)
	} else {
		printedDestroy(t, out, tc.summary)
	}
	out, code := c.runCode("destroy", "-auto-approve")
	if code != 1 {
		t.Fatalf("the destroy exited %d, want 1:\n%s", code, out)
	}
	if now := c.must("state", "pull"); now != held {
		t.Errorf("the refused destroy changed the state:\n%s", now)
	}
	command := printedDestroy(t, out, tc.summary)
	if command == nil {
		return
	}
	c.must(append(command, "-auto-approve")...)
	requireNoManagedState(t, c)
	for _, object := range tc.gone {
		if status, _, err := readFakeStore(object); err != nil || status != http.StatusNotFound {
			t.Errorf("%s answers %d after the destroy, want 404: %v", object, status, err)
		}
	}
	if out, code := other.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the plan of the other state exited %d, want 0:\n%s", code, out)
	}
}

func TestAccRefusedPlan_NamesADestroyThatWorks(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const allow = "  allow_replace = true\n"
	const otherRegion = "eu-west-1"
	project := "/v1/regions/" + accRegion + "/projects/" + accProject
	networks, subnets := project+"/networking/networks/", "/subnets/"
	clusters, groups := project+"/compute/clusters/", project+"/compute/instance-groups/"
	depends := "\n  depends_on = [terraform_data.up]\n"
	workers := fmt.Sprintf("%q = { node_count = 1 }", accWorkerPool)
	hosts := fmt.Sprintf("%q = { size = 1 }", accWorkerPool)
	cluster := func(name, ref, pools, more string) string {
		return editedObject(clusterType, name, ref, pools, more+depends)
	}
	remoteType := strings.Replace(clusterTypeRef, accRegion, otherRegion, 1)
	pool := "/v1/regions/" + accRegion + "/networking/address-pools/" + accAddressPool
	subnet := func(name, pool string, length int) string {
		return dependentNetwork("net", name+"-net", "") + fmt.Sprintf(`
resource %q "test" {
  id            = %q
  network       = %s.net.id
  address_pool  = %q
  prefix_length = %d
  allow_replace = true
}
`, subnetType, name, networkType, pool, length)
	}
	subnetGone := func(name string) []string {
		return []string{networks + name + "-net" + subnets + name, networks + name + "-net"}
	}
	user := func(name string) string {
		return fmt.Sprintf(`ssh_access = [{ username = %q, ssh_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL a"] }]`, name)
	}
	for _, tc := range []refusedPlan{
		{"acc-way-ssh-user", cluster("acc-way-ssh-user", clusterTypeRef, workers, user("ops")),
			cluster("acc-way-ssh-user", clusterTypeRef, workers, user("dev")),
			"Changing `ssh_access` would replace", []string{clusters + "acc-way-ssh-user"}},
		{"acc-way-ssh-keys", cluster("acc-way-ssh-keys", clusterTypeRef, workers, user("ops")),
			cluster("acc-way-ssh-keys", clusterTypeRef, workers, allow+`ssh_access = [{ username = "dev" }]`),
			"An SSH user has no keys", []string{clusters + "acc-way-ssh-keys"}},
		{"acc-way-label", cluster("acc-way-label", clusterTypeRef, workers, ""),
			cluster("acc-way-label", boundsVersion("gpu-poolgrow", "eeeeeeee", 1), `workers = { node_count = 2, labels = { "kubernetes.io/role" = "x" } }`, allow),
			"Invalid node label key", []string{clusters + "acc-way-label"}},
		{"acc-way-label-role", cluster("acc-way-label-role", boundsVersion("gpu-poolgrow", "eeeeeeee", 1), "workers = { node_count = 2 }", ""),
			cluster("acc-way-label-role", clusterTypeRef, workers+`, "control-plane" = { node_count = 1, labels = { role = "system" } }`, allow),
			"Labels and taints need a worker pool", []string{clusters + "acc-way-label-role"}},
		{"acc-way-region", dependentNetwork("test", "acc-way-region", ""),
			dependentNetwork("test", "acc-way-region", fmt.Sprintf("region = %q", otherRegion)),
			"This resource's region isn't its project's", []string{networks + "acc-way-region"}},
		{"acc-way-region-allowed", dependentNetwork("test", "acc-way-region-allowed", ""),
			dependentNetwork("test", "acc-way-region-allowed", fmt.Sprintf("region = %q\n%s", otherRegion, allow)),
			"This resource's region isn't its project's", []string{networks + "acc-way-region-allowed"}},
		{"acc-way-type", cluster("acc-way-type", clusterTypeRef, workers, ""),
			cluster("acc-way-type", remoteType, workers, ""),
			"The cluster type is in another region", []string{clusters + "acc-way-type"}},
		{"acc-way-type-allowed", cluster("acc-way-type-allowed", clusterTypeRef, workers, ""),
			cluster("acc-way-type-allowed", remoteType, workers, allow),
			"The cluster type is in another region", []string{clusters + "acc-way-type-allowed"}},
		{"acc-way-type-group", editedObject(instanceGroupType, "acc-way-type-group", clusterTypeRef, hosts, depends),
			editedObject(instanceGroupType, "acc-way-type-group", remoteType, hosts, allow+depends),
			"The cluster type is in another region", []string{groups + "acc-way-type-group"}},
		{"acc-way-size", subnet("acc-way-size", pool, 24), subnet("acc-way-size", pool, 9),
			"The subnet's prefix_length is outside its address pool's range", subnetGone("acc-way-size")},
		{"acc-way-pool", subnet("acc-way-pool", pool, 24),
			subnet("acc-way-pool", strings.Replace(pool, accRegion, otherRegion, 1), 24),
			"The address pool is in another region", subnetGone("acc-way-pool")},
		{"acc-way-new-subnet", dependentNetwork("net", "acc-way-new-subnet-net", ""),
			subnet("acc-way-new-subnet", "https://example.com/pools/x", 24),
			"Invalid address_pool URI", subnetGone("acc-way-new-subnet")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			followRefusedPlan(t, tc)
		})
	}
}
