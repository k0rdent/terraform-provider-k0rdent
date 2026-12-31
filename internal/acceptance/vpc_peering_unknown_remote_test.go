package acceptance

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const uncheckedRemoteSummary = "The peering is deleted before its new remote VPC can be checked"

var advisedCommand = regexp.MustCompile(`(?m)^[│ ]*    terraform (.*)$`)

// uncheckedRemoteAdvice plans, expects the warning, and returns the arguments
// of the one command it gives.
func uncheckedRemoteAdvice(t *testing.T, c *cliRun) []string {
	t.Helper()
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Fatalf("plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "the plan", out, "Warning: "+uncheckedRemoteSummary, "deletes the peering first",
		"no peering is left until you correct `remote_vpc` and apply again", "Don't use `-target`")
	_, warning, _ := strings.Cut(out, uncheckedRemoteSummary)
	commands := advisedCommand.FindAllStringSubmatch(warning, -1)
	if len(commands) != 1 {
		t.Fatalf("the warning gives %d commands, want 1:\n%s", len(commands), out)
	}
	return append(strings.Fields(commands[0][1]), "-auto-approve")
}

// The remote VPC is replaced under the same ID. The warning's command replaces
// the peering with it, and leaves an unrelated peering alone.
func TestAccVPC_PeeringFollowsItsReplacedRemoteCluster(t *testing.T) {
	t.Parallel()
	for name, remote := range map[string]string{"cluster": clusterType + ".b.vpc", "data": "data.k0rdent_vpc.b.self_link"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, peer, kept := "acc-follow-a-"+name, "acc-follow-b-"+name, "acc-follow-p-"+name, "acc-follow-k-"+name
			c := newCLIRun(t)
			c.write(vpcOwnerConfig(a) + strings.Replace(vpcOwnerConfig(b), `"test"`, `"b"`, 1) + fmt.Sprintf(`
data "k0rdent_vpc" "b" {
  id         = "vpc-%[1]s"
  depends_on = [%[2]s.b]
}
resource %[3]q "test" {
  id         = %[4]q
  vpc        = %[2]s.test.vpc
  remote_vpc = %[5]s
}
resource %[3]q "kept" {
  id         = %[6]q
  vpc        = %[2]s.test.vpc
  remote_vpc = "/v1/regions/%[7]s/projects/other/networking/vpcs/vpc-far"
}
`, b, clusterType, peeringType, peer, remote, kept, accRegion))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			peerings, remoteVPC := vpcAPIPath(accProject, "vpc-"+a)+"/peerings/", vpcAPIPath(accProject, "vpc-"+b)
			peerUID, keptUID, vpcUID := fakeUID(t, peerings+peer), fakeUID(t, peerings+kept), fakeUID(t, remoteVPC)

			c.must("taint", clusterType+".b")
			c.must(uncheckedRemoteAdvice(t, c)...)
			if fakeUID(t, remoteVPC) == vpcUID {
				t.Fatal("the remote VPC wasn't replaced, so this test shows nothing")
			}
			if fakeUID(t, peerings+peer) == peerUID {
				t.Error("the peering still belongs to the replaced VPC")
			}
			if now := fakeUID(t, peerings+kept); now != keptUID {
				t.Errorf("the unrelated peering is %s, want %s", now, keptUID)
			}
			c.must("plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}

// A remote_vpc that is known only at apply can't be checked before the old
// peering is deleted. The plan says so, and what it says happens.
func TestAccVPC_PeeringReplacedByAnUnknownRemote(t *testing.T) {
	t.Parallel()
	const cluster, name, kept = "acc-unknown-owner", "acc-unknown-peer", "acc-unknown-kept"
	base := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/"
	first, second := base+"vpc-inference", base+"vpc-training"
	peerings := vpcAPIPath(accProject, "vpc-"+cluster) + "/peerings/"
	config := func(remote string) string {
		return vpcOwnerConfig(cluster) + fmt.Sprintf(`
resource "terraform_data" "url" {
  input = %[1]q
}
resource %[2]q "test" {
  id         = %[3]q
  vpc        = "vpc-%[4]s"
  remote_vpc = terraform_data.url.output
  depends_on = [%[5]s.test]
}
resource %[2]q "kept" {
  id         = %[6]q
  vpc        = "vpc-%[4]s"
  remote_vpc = %[7]q
  depends_on = [%[5]s.test]
}
`, remote, peeringType, name, cluster, clusterType, kept, base+"vpc-far")
	}
	c := newCLIRun(t)
	c.write(config(first))
	c.destroyOnCleanup()
	quiet := func(when string, want int, args ...string) {
		t.Helper()
		out, code := c.runCode(slices.Concat([]string{"plan", "-detailed-exitcode"}, args)...)
		if code != want || strings.Contains(out, uncheckedRemoteSummary) {
			t.Fatalf("%s: plan exited %d, want %d without the warning:\n%s", when, code, want, out)
		}
	}
	quiet("a create", 2)
	c.must("apply", "-auto-approve")
	uid, keptUID := fakeUID(t, peerings+name), fakeUID(t, peerings+kept)
	quiet("no change", 0)

	c.write(config(second))
	quiet("a destroy", 2, "-destroy")
	c.must(uncheckedRemoteAdvice(t, c)...)
	if fakeUID(t, peerings+name) == uid {
		t.Error("the peering wasn't replaced")
	}
	quiet("after the replacement", 0)

	c.write(config("https://other.example.org" + first))
	if out, ok := c.run(uncheckedRemoteAdvice(t, c)...); ok || !strings.Contains(out, "Error: "+otherHostSummary) {
		t.Fatalf("apply succeeded = %t, want an error about the host:\n%s", ok, out)
	}
	if status, _, err := readFake(peerings + name); err != nil || status != http.StatusNotFound {
		t.Fatalf("the peering answers %d %v, want 404", status, err)
	}
	c.write(config(first))
	c.must("apply", "-auto-approve")
	quiet("after the correction", 0)
	if now := fakeUID(t, peerings+kept); now != keptUID {
		t.Errorf("the other peering is %s, want %s", now, keptUID)
	}
	c.must("destroy", "-auto-approve")
}
