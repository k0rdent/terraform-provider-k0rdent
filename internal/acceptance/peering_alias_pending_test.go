package acceptance

import (
	"fmt"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccVPC_PeeringRemoteOwnerPlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it uses a literal ID for a VPC created by the fake")
	for _, mode := range []string{"across aliases", "absent adopt-only", "unrelated owner"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkPeeringRemoteOwnerPlan(t, mode)
		})
	}
}

func checkPeeringRemoteOwnerPlan(t *testing.T, mode string) {
	t.Helper()
	tag := strings.ReplaceAll(mode, " ", "-")
	local, remote := "acc-peer-local-"+tag, "acc-peer-remote-"+tag
	c := newCLIRun(t)
	c.write(vpcOwnerConfig(local))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()

	config := peeringConfig(local, "acc-peer-"+tag, "vpc-"+remote)
	owner := instanceGroupConfig(remote, 1)
	switch mode {
	case "across aliases":
		config = strings.Replace(config, fmt.Sprintf("resource %q \"test\" {", peeringType),
			fmt.Sprintf("resource %q \"test\" {\n  provider = %s.remote", peeringType, provider.ProviderTypeName), 1)
		aliases := fmt.Sprintf("provider %[1]q {}\nprovider %[1]q { alias = \"remote\" }\n", provider.ProviderTypeName)
		config = aliases + config
		config = addPeeringOwnerDependency(config, instanceGroupType+".test")
	case "absent adopt-only":
		owner = strings.Replace(clusterConfig(remote, 1), "\"test\" {", "\"remote\" {\n  adopt_only = true", 1)
		config = addPeeringOwnerDependency(config, clusterType+".remote")
	case "unrelated owner":
		owner = instanceGroupConfig(remote+"-unrelated", 1)
		// Order the two plans through the existing local cluster. The peering
		// names a literal ID and has no direct dependency on the new group.
		config = strings.Replace(config, fmt.Sprintf("resource %q \"test\" {", clusterType),
			fmt.Sprintf("resource %q \"test\" {\n  depends_on = [%s.test]", clusterType, instanceGroupType), 1)
	}
	c.write(config + owner)
	out := c.must("plan", "-out=peer.tfplan")
	switch mode {
	case "across aliases":
		mustNotSay(t, "plan with pending owner across aliases", out, "Remote VPC not found")
		mustSay(t, "plan with pending owner across aliases", out, "This plan could not verify the remote VPC")
		c.must("apply", "peer.tfplan")
	case "absent adopt-only":
		mustSay(t, "plan with absent adopt-only owner", out, "Warning: Remote VPC not found", "vpc-"+remote)
	case "unrelated owner":
		mustSay(t, "plan with unrelated owner", out, "Warning: This plan could not verify the remote VPC", "vpc-"+remote)
		out, code := c.runCode("apply", "peer.tfplan")
		if code != 1 {
			t.Errorf("applying the plan with a mistyped literal ID exited %d, want 1", code)
		}
		mustSay(t, "apply with a mistyped literal ID", out, "Remote VPC not found", "vpc-"+remote)
		c.write(strings.Replace(config, fmt.Sprintf("remote_vpc = %q", "vpc-"+remote),
			"remote_vpc = "+instanceGroupType+".test.vpc", 1) + owner)
		c.must("apply", "-auto-approve")
	}
}

func addPeeringOwnerDependency(config, owner string) string {
	return strings.Replace(config, "depends_on   = ["+clusterType+".test]", "depends_on   = ["+clusterType+".test, "+owner+"]", 1)
}
