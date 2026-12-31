package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccCreateToken_PublishedRecoveryForKindsWithoutTags(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it removes local state rows before recovering their objects")
	for _, tc := range []struct {
		kind, addr, args string
		path             func(map[string]string) string
	}{
		{projectType, projectAddr, fmt.Sprintf("organization_id = %q", accOrg), projectPath},
		{fileStoreType, fileStoreAddr, "share_type = \"general\"\n  capacity_gib = 1024", fileStorePath},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			for _, explicit := range []bool{false, true} {
				t.Run(fmt.Sprintf("explicit_id=%t", explicit), func(t *testing.T) {
					checkUntaggedTokenRecovery(t, tc.kind, tc.addr, tc.args, tc.path, explicit)
				})
			}
		})
	}
}

func checkUntaggedTokenRecovery(t *testing.T, kind, addr, args string, path func(map[string]string) string, explicit bool) {
	t.Helper()
	c := newCLIRun(t)
	config := fmt.Sprintf("resource %q \"test\" {\n  %s\n  create_token = %q\n", kind, args, "published-recovery-"+kind)
	if explicit {
		config += "  id = \"acc-published-explicit\"\n"
	}
	c.write(config + "}\n" + fmt.Sprintf("output \"resource_id\" { value = %s.id }", addr))
	c.must("apply", "-auto-approve")
	id := strings.TrimSpace(c.must("output", "-raw", "resource_id"))
	uid := c.heldUID(addr)

	c.must("state", "rm", addr)
	if explicit {
		c.step("retry with an explicit ID", 1, "already exists", "apply", "-auto-approve")
		requireNoManagedState(t, c)
		c.write(config + fmt.Sprintf("  adopt_uid = %q\n}\n", uid))
	}
	c.must("apply", "-auto-approve")
	if got := c.heldUID(addr); got == "" || got != uid {
		t.Fatalf("recovered UID = %q, want %q", got, uid)
	}
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
	awaitFakeGone(t, path(map[string]string{"id": id, "organization_id": accOrg, "project": accProject, "region": accRegion}))
}
