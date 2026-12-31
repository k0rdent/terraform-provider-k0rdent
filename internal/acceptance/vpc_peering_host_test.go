package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

const otherHostSummary = "The remote VPC's URL is on another host"

func requireOtherHostRefusal(t *testing.T, c *cliRun, object string) {
	t.Helper()
	unsent := c.sendsNothingTo(object)
	for _, saved := range []bool{false, true} {
		plan := []string{"plan", "-detailed-exitcode"}
		apply := []string{"apply", "-auto-approve"}
		if saved {
			plan, apply = append(plan, "-refresh=false", "-out=host.tfplan"), []string{"apply", "host.tfplan"}
		}
		if out, code := c.runCode(plan...); code != 2 || !strings.Contains(out, "Warning: "+otherHostSummary) {
			t.Fatalf("plan exited %d, want 2 with a warning about the host:\n%s", code, out)
		}
		if out, ok := c.run(apply...); ok || !strings.Contains(out, "Error: "+otherHostSummary) {
			t.Fatalf("apply succeeded = %t, want an error about the host:\n%s", ok, out)
		}
	}
	unsent("a remote VPC on another host")
}

// A URL copied from another landscape names a VPC there. Its path can name
// another VPC here, so the peering must not be made.
func TestAccVPC_PeeringRemoteOnAnotherHost(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const cluster, name, kept = "acc-host-owner", "acc-host-peer", "acc-host-kept"
	const foreign = "https://other.example.org"
	base := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/"
	first, second := base+"vpc-inference", base+"vpc-training"
	keptObject := vpcAPIPath(accProject, "vpc-"+cluster) + "/peerings/" + kept
	object := vpcAPIPath(accProject, "vpc-"+cluster) + "/peerings/" + name
	config := func(remote, extra string) string {
		return vpcOwnerConfig(cluster) + fmt.Sprintf(`
resource %[1]q "kept" {
  id         = %[2]q
  vpc        = "vpc-%[3]s"
  remote_vpc = %[4]q
  depends_on = [%[5]s.test]
}
`, peeringType, kept, cluster, base+"vpc-far", clusterType) + fmt.Sprintf(`
resource %q "test" {
  id         = %q
  vpc        = "vpc-%s"
  remote_vpc = %q
  depends_on = [%s.test]
%s}
`, peeringType, name, cluster, remote, clusterType, extra)
	}

	c := newCLIRun(t)
	destroyed := false
	t.Cleanup(func() {
		if !destroyed {
			c.write(config(first, ""))
			c.must("destroy", "-auto-approve")
		}
	})
	c.write(strings.Split(config(first, ""), "\nresource \""+peeringType+"\" \"test\"")[0])
	c.must("apply", "-auto-approve")
	keptUID := fakeUID(t, keptObject)

	c.write(config(foreign+first, ""))
	requireOtherHostRefusal(t, c, object)

	// The advice of the message, word for word.
	out, _ := c.runCode("plan")
	if line := fmt.Sprintf("remote_vpc = %q", first); !strings.Contains(out, line) {
		t.Fatalf("the warning doesn't give the line %s:\n%s", line, out)
	}
	c.write(config(first, ""))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, object)

	same := func(remote string) {
		t.Helper()
		c.write(config(remote, ""))
		c.must("apply", "-auto-approve")
		c.must("plan", "-detailed-exitcode")
		if now := fakeUID(t, object); now != uid {
			t.Fatalf("%s replaced the peering %s by %s", remote, uid, now)
		}
	}
	same(c.endpoint() + first)
	// Nothing is sent for the peering that's there already.
	same(foreign + first)
	same(first)

	for _, tc := range []struct{ what, remote, extra string }{
		{"another path", foreign + second, ""},
		{"another path, create first", foreign + second, "  lifecycle {\n    create_before_destroy = true\n  }\n"},
	} {
		t.Log(tc.what)
		c.write(config(tc.remote, tc.extra))
		requireOtherHostRefusal(t, c, object)
		if now := fakeUID(t, object); now != uid {
			t.Fatalf("%s: the refused change left peering %s, want %s", tc.what, now, uid)
		}
	}
	if now := fakeUID(t, keptObject); now != keptUID {
		t.Errorf("the other peering is %s, want %s", now, keptUID)
	}
	c.must("destroy", "-auto-approve")
	destroyed = true
	requireNoManagedState(t, c)
}

// The refused configuration must not stop a destroy when the peering was
// never made.
func TestAccVPC_PeeringRemoteOnAnotherHostDestroys(t *testing.T) {
	t.Parallel()
	const cluster = "acc-host-destroy"
	c := newCLIRun(t)
	c.write(peeringConfig(cluster, "acc-host-never", "https://other.example.org/v1/regions/"+accRegion+"/projects/other/networking/vpcs/vpc-inference"))
	c.destroyOnCleanup()
	if out, ok := c.run("apply", "-auto-approve"); ok || !strings.Contains(out, "Error: "+otherHostSummary) {
		t.Fatalf("apply succeeded = %t, want an error about the host:\n%s", ok, out)
	}
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
