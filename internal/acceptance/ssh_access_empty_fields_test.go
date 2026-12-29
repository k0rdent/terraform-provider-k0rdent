package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const normalizedKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBmp6b9eead9KG+K/3fmxntRsFaanrf2V9865hkrILhL abe"

func requireNoChanges(t *testing.T, c *cliRun, after string) {
	t.Helper()
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("the plan after %s exited %d, want 0:\n%s", after, code, out)
	}
}

// rewriteState edits the state file as text, to stand for one an earlier
// provider wrote.
func rewriteState(t *testing.T, c *cliRun, old, replacement string) {
	t.Helper()
	path := filepath.Join(c.dir, "terraform.tfstate")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), old) {
		t.Fatalf("the state doesn't hold %s:\n%s", old, raw)
	}
	writeFile(t, path, strings.ReplaceAll(string(raw), old, replacement))
}

// TestAccNormalized_EmptySSHUserFields checks that omitted empty sudo and
// display name fields in responses don't count as changes to `ssh_access`.
// Changing the sudo setting still triggers replacement.
func TestAccNormalized_EmptySSHUserFields(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, tc := range []struct{ typeName, address, noun, name, pools string }{
		{clusterType, clusterAddr, "cluster", "acc-empty-ssh-cluster", ""},
		{instanceGroupType, instanceGroupAddr, "instance group", "acc-empty-ssh-group",
			"node_pool = {\n    \"" + accWorkerPool + "\" = { size = 1 }\n  }"},
	} {
		t.Run(tc.typeName, func(t *testing.T) {
			t.Parallel()
			// The first apply determines the sudo setting for test user zoe.
			config := func(ops, displayName string) string {
				return fmt.Sprintf(`
resource "terraform_data" "sudo" { input = "" }

locals {
  sudo = { ops = %q, zoe = terraform_data.sudo.output, adam = "ALL=(ALL) NOPASSWD:ALL" }
}

resource %q "test" {
  id           = %q
  cluster_type = %q
  %s
  ssh_access = [for user, sudo in local.sudo : {
    username        = user
    ssh_public_keys = [%q]
    sudo            = sudo
    %s
  }]
}
`, ops, tc.typeName, tc.name, clusterTypeRef, tc.pools, normalizedKey, displayName)
			}
			empty := config("", `display_name = ""`)
			c := newCLIRun(t)
			c.write(formatHCL(empty))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "the create")
			uid := c.heldUID(tc.address)
			if uid == "" {
				t.Fatal("the create recorded no UID")
			}

			c.write(formatHCL(config("ALL=(ALL) ALL", `display_name = ""`)))
			if out, code := c.runCode("plan"); code == 0 || !refusal("ssh_access", tc.noun).MatchString(out) {
				t.Fatalf("a real sudo planned with exit %d, want the replacement refused:\n%s", code, out)
			}

			c.write(formatHCL(config("", "")))
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "leaving display_name out")
			c.write(formatHCL(empty))
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "writing display_name again")

			rewriteState(t, c, `"sudo": ""`, `"sudo": null`)
			rewriteState(t, c, `"display_name": ""`, `"display_name": null`)
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "an apply over an earlier provider's state")

			c.must("state", "rm", tc.address)
			c.must("import", tc.address, tc.name)
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "an import")
			if got := c.heldUID(tc.address); got != uid {
				t.Errorf("the object was replaced: UID %q, want %q", got, uid)
			}
		})
	}
}
