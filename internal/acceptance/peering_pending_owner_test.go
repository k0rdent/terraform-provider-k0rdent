package acceptance

import (
	"strings"
	"testing"
)

func TestAccVPC_PeeringReplacementChecksRemoteWithAnotherOwnerPlanned(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it inspects the peering after a refused replacement")
	const near, far, peer = "acc-peer-pending-near", "acc-peer-pending-far", "acc-peer-pending"
	const missing = "vpc-acc-peer-pending-missing"
	c := newCLIRun(t)
	original := peeringConfig(near, peer, "vpc-"+far) + instanceGroupConfig(far, 1)
	c.write(strings.Replace(original, "depends_on   = ["+clusterType+".test]", "depends_on   = ["+clusterType+".test, "+instanceGroupType+".test]", 1))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	path := vpcAPIPath(accProject, "vpc-"+near) + "/peerings/" + peer
	uid := fakeUID(t, path)
	deleted := countRequests(t, "DELETE", path)
	replacement := strings.Replace(original, `"vpc-`+far+`"`, `"`+missing+`"`, 1)
	replacement = strings.Replace(replacement, "depends_on   = ["+clusterType+".test]", "depends_on   = ["+clusterType+".test, "+instanceGroupType+".unrelated]", 1)
	c.write(replacement +
		strings.Replace(instanceGroupConfig("acc-peer-unrelated", 1), `"test"`, `"unrelated"`, 1) +
		"\noutput \"owner\" { value = " + instanceGroupType + ".unrelated.id }\n")
	out, code := c.runCode("plan", "-out=peering.tfplan", "-parallelism=1")
	if code != 0 || !strings.Contains(out, "Remote VPC not found") || !strings.Contains(out, missing) {
		t.Errorf("plan exited %d without identifying the missing remote VPC:\n%s", code, out)
	}
	out, code = c.runCode("apply", "-parallelism=1", "peering.tfplan")
	if code != 1 || !strings.Contains(out, "Remote VPC not found") || !strings.Contains(out, missing) {
		t.Errorf("apply exited %d without a refusal naming the missing remote VPC:\n%s", code, out)
	}
	deleted(0)
	if got := fakeUID(t, path); got != uid {
		t.Errorf("original peering UID is %q, want %q", got, uid)
	}
	c.must("destroy", "-auto-approve")
}
