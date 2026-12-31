//go:build unix

package acceptance

import (
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
)

// The saved dependency makes the CLI run the group's delete before the
// cluster's update. The refusal keeps the group in state for a later delete.
func TestAccCluster_SecurityGroupRemovalIsOrderedBeforeDetach(t *testing.T) {
	fakeOnly(t, "it records the order of API requests against the fake")
	t.Parallel()
	checkSecurityGroupRemoval(t, "acc-detach-group", false)
}

func TestAccCluster_SecurityGroupRemovalWithUnreadableAttachments(t *testing.T) {
	fakeOnly(t, "it refuses the attachment list against the fake")
	t.Parallel()
	checkSecurityGroupRemoval(t, "acc-detach-unreadable", true)
}

func checkSecurityGroupRemoval(t *testing.T, name string, forbidAttachments bool) {
	t.Helper()
	groupName := name + "-sg"
	groupPath := securityGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": groupName})
	c := newCLIRun(t)
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv("K0RDENT_ENDPOINT", recorder.endpoint)
	var attachmentDenied atomic.Bool
	if forbidAttachments {
		recorder.setResponseEdit(func(resp *http.Response) error {
			if resp.Request.Method == http.MethodGet && resp.Request.URL.Path == groupPath+"/attachments" {
				attachmentDenied.Store(true)
				return rewriteResponse(resp, http.StatusForbidden, nil)
			}
			return nil
		})
	}
	conf := func(groups string) string { return replaceableCluster(name, "  security_groups = "+groups+"\n") }
	group := typedGroup("held", groupName, "")
	c.write(group + conf("["+securityGroupType+".held.id]"))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.heldUID(clusterAddr)
	groupUID := c.heldUID(securityGroupType + ".held")

	start := recorder.mark()
	c.write(conf("[]"))
	plan := c.must("plan", "-out=detach.tfplan")
	mustSay(t, "combined plan", plan, "1 to change, 1 to destroy")
	graph := c.must("graph", "-plan=detach.tfplan")
	mustSay(t, "apply graph", graph, `"[root] k0rdent_kubernetes_cluster.test" -> "[root] k0rdent_security_group.held (destroy)"`)
	out, code := c.runCode("apply", "-parallelism=1", "detach.tfplan")
	var writes []pipelineRequest
	for _, row := range recorder.snapshot()[start:] {
		if row.method == http.MethodPatch || row.method == http.MethodDelete {
			writes = append(writes, row)
		}
	}
	t.Logf("combined apply exited %d and sent %v", code, writes)
	want := []pipelineRequest{{method: http.MethodDelete, path: groupPath, status: http.StatusConflict}}
	if code != 1 || !slices.Equal(writes, want) {
		t.Fatalf("combined apply exited %d and sent %v, want one refused delete:\n%s", code, writes, out)
	}
	if forbidAttachments && !attachmentDenied.Load() {
		t.Fatal("the provider didn't read the attachment list")
	}
	mustSay(t, "refusal", out, "CONFLICT_IN_USE", "Keep the security group in the configuration", "remove its attachments and apply", "remove the security group and apply again")
	if got := c.heldUID(securityGroupType + ".held"); got != groupUID {
		t.Fatalf("the refused delete changed the group UID from %q to %q", groupUID, got)
	}
	c.write(group + conf("[]"))
	mustSay(t, "detach", c.must("apply", "-auto-approve"), "0 added, 1 changed, 0 destroyed")
	c.write(conf("[]"))
	mustSay(t, "delete", c.must("apply", "-auto-approve"), "0 added, 0 changed, 1 destroyed")
	if got := c.heldUID(clusterAddr); got != uid {
		t.Fatalf("detach changed the cluster UID from %q to %q", uid, got)
	}
	replacementStoredUID(t, groupPath, http.StatusNotFound)
}
