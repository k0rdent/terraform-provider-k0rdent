package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
)

func readPublishedFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("../..", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func publishedBlock(t *testing.T, path, kind string, labels ...string) string {
	t.Helper()
	config, diags := hclwrite.ParseConfig([]byte(readPublishedFile(t, path)), path, hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	block := config.Body().FirstMatchingBlock(kind, labels)
	if block == nil {
		t.Fatalf("%s has no %s %v", path, kind, labels)
	}
	return string(block.BuildTokens(nil).Bytes()) + "\n"
}

const publishedNetwork = "examples/resources/k0rdent_network/resource.tf"

func TestAccNetwork_PublishedSubnetDataSource(t *testing.T) {
	if !againstFake(t) {
		return
	}
	t.Parallel()

	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	const id = "acc-published-pods"
	const network = "vpc-" + id + "-net"
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	c.addEnv("TF_VAR_cluster_network_id", network)
	all := publishedBlock(t, "examples/data-sources/k0rdent_networks/data-source.tf", "data", "k0rdent_networks", "all")
	all = strings.ReplaceAll(all, clusterType+".training", clusterAddr)
	example := readPublishedFile(t, "examples/data-sources/k0rdent_subnets/data-source.tf")
	// In this workspace the chosen network appears when the cluster is created.
	const pods = `data "k0rdent_subnets" "pods" {`
	example = strings.Replace(example, pods, pods+"\n  depends_on = ["+clusterAddr+"]", 1)
	c.write(clusterConfig(id, 1) + all + example + `
output "pod_cidrs" {
  value = data.k0rdent_subnets.pods.cidrs
}
output "pod_network" {
  value = data.k0rdent_subnets.pods.network
}
`)
	c.must("init")
	c.must("plan")
	c.must("apply", "-auto-approve")
	if got := strings.TrimSpace(c.must("output", "-json", "pod_cidrs")); got != `["10.90.0.0/24"]` {
		t.Fatalf("pod CIDRs = %s", got)
	}
	if got := strings.TrimSpace(c.must("output", "-raw", "pod_network")); got != network {
		t.Fatalf("pod network = %q, want %q", got, network)
	}
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
	awaitFakeGone(t, clusterAPIPath(id))
	awaitFakeGone(t, projectAPIPath("/networking/security-groups/from-pods"))
}

func TestAccNetwork_PublishedSingleHostSubnet(t *testing.T) {
	if !againstFake(t) {
		return
	}
	t.Parallel()

	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	network := publishedBlock(t, publishedNetwork, "resource", networkType, "training")
	c.write(network + readPublishedFile(t, "examples/resources/k0rdent_subnet/resource-single-host.tf"))
	c.must("init")
	c.must("plan")
	c.must("apply", "-auto-approve")
	if got := strings.TrimSpace(c.must("output", "-raw", "api_vip")); !strings.HasSuffix(got, "/32") {
		t.Fatalf("VIP CIDR = %q, want a /32", got)
	}
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
	awaitFakeGone(t, projectAPIPath("/networking/networks/training-fabric/subnets/api-vip"))
	awaitFakeGone(t, projectAPIPath("/networking/networks/training-fabric"))
}

func TestAccNetwork_PublishedInfiniBandRollbackToV010(t *testing.T) {
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, "it creates and removes fabrics on the fake")
	t.Parallel()

	rc, err := os.ReadFile(mirrorRelease(t, "0.1.0"))
	if err != nil {
		t.Fatal(err)
	}
	const mismatch = "Changing `infiniband` would replace this network"
	for _, tc := range []struct {
		name, omitted, flags string
	}{
		{name: "published example"},
		{name: "explicit ip_over_ib false", flags: "index0 = false\n    ip_over_ib = false"},
		{name: "existing network with index0 omitted", omitted: "index0", flags: "ip_over_ib = true"},
		{name: "existing network with ip_over_ib omitted", omitted: "ip_over_ib", flags: "index0 = false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCLIRunWithConfig(t, func() string { return string(rc) })
			c.addEnv("TF_PLUGIN_CACHE_DIR", "")
			example := publishedBlock(t, publishedNetwork, "resource", networkType, "gpu_interconnect")
			if tc.flags != "" {
				example = fmt.Sprintf(`
resource %q "gpu_interconnect" {
  id = "gpu-interconnect"
  infiniband = {
    partition  = "training"
    %s
  }
}
`, networkType, tc.flags)
			}
			pin := func(version string) {
				writeFile(t, filepath.Join(c.dir, "main.tf"), requirePrevious(version)+example)
				c.must("init", "-upgrade")
			}
			pin(candidateVersion)
			original := example
			t.Cleanup(func() {
				example = original
				pin(candidateVersion)
				c.must("destroy", "-auto-approve")
			})
			c.must("apply", "-auto-approve")
			c.must("plan", "-detailed-exitcode")
			c.must("apply", "-refresh-only", "-auto-approve")
			pin("0.1.0")
			if tc.omitted != "" {
				c.step("rollback plan", 1, mismatch, "plan", "-detailed-exitcode")
				c.step("rollback destroy", 1, mismatch, "destroy", "-auto-approve")
				pin(candidateVersion)
			}

			switch tc.omitted {
			case "index0":
				// The newer provider already reads false. Setting it in HCL
				// later leaves the API value absent and v0.1.0 still refuses.
				pin(candidateVersion)
				example = strings.Replace(example, "ip_over_ib = true", "ip_over_ib = true\n    index0 = false", 1)
				pin(candidateVersion)
				c.must("plan", "-detailed-exitcode")
				pin("0.1.0")
				c.step("rollback after setting index0 on the existing fabric", 1, mismatch, "plan", "-detailed-exitcode")
				pin(candidateVersion)
			case "ip_over_ib":
				example = strings.Replace(example, "index0 = false", "index0 = false\n    ip_over_ib = false", 1)
				pin(candidateVersion)
				c.step("set ip_over_ib on the existing fabric", 1, mismatch, "plan", "-detailed-exitcode")
				example = original
				pin(candidateVersion)
			}
			c.must("plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
			awaitFakeGone(t, projectAPIPath("/networking/networks/gpu-interconnect"))
		})
	}
}
