package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_UnrecordedClusterCanOmitSSHUserText(t *testing.T) {
	cli := cliUnderTest(t)
	for field, value := range map[string]string{"sudo": "ALL=(ALL) ALL", nameDisplayName: "Ops user"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.NoProof)
			w.set(map[string]any{nameSSHAccess: takeoverSSHUser(field, value)})
			w.applies()
			// Model a row from an earlier provider on a platform that never
			// reported SSH access. Its configured user is already in state.
			keys := unmanagedPoolPrivateKeys(t, w.row.private)
			delete(keys, sshAccessRecordedKey.name)
			var err error
			w.row.private, err = json.Marshal(keys)
			if err != nil {
				t.Fatal(err)
			}
			w.p.hide = func(path string) bool { return path == w.path()+"/ssh-access" }
			w.cli = cli
			w.set(map[string]any{nameSSHAccess: takeoverSSHUser("", nil)})
			w.p.forget()
			out := w.step()
			if out.failed() || out.action != coreUpdate || out.row == nil || w.sent() != "" {
				t.Fatalf("plan %q, errors %q %q, row present %t, writes %q", out.action, out.planErrs, out.applyErrs, out.row != nil, w.sent())
			}
			containsAll(t, "plan warning", strings.Join(out.planWarns, "\n"), "`ssh_access`", "recorded, not sent")
			checkUnrecordedSSHUserText(t, out.row, field)
		})
	}
}

func checkUnrecordedSSHUserText(t *testing.T, row *coreRow, field string) {
	t.Helper()
	var state map[string]tftypes.Value
	var users []tftypes.Value
	var user map[string]tftypes.Value
	if row.value.As(&state) != nil || state[nameSSHAccess].As(&users) != nil ||
		len(users) != 1 || users[0].As(&user) != nil || !user[field].IsNull() {
		t.Fatalf("expected the row to record one user without %s", field)
	}
}
