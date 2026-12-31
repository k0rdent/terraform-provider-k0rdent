package acceptance

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"strings"
	"testing"
)

// TestAccTokenDigest_FollowsTheTag checks for an empty plan and a cluster
// digest matching the live tag after creation, token edits, import, a move, and
// replacement. The other resource types in this test write the token only at
// creation and store no digest.
func TestAccTokenDigest_FollowsTheTag(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	eachTagDriftKind(t, "acc-tf", "", func(t *testing.T, c *cliRun, k tagDriftKind) {
		base := strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1)
		if k.typ != securityGroupType {
			base = inLast(base, "  allow_replace = true\n")
		}
		address := k.address()
		settled := func(step string) {
			t.Helper()
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
				t.Errorf("%s: the next plan isn't empty, exit %d:\n%s", step, code, out)
			}
			want := ""
			if k.typ == clusterType {
				want = fmt.Sprintf("%x", sha256.Sum256([]byte(fakeTags(t, k.path)[createTokenKey])))
			}
			if digest := rowTokenDigest(t, c, address); digest != want {
				t.Errorf("%s: the row holds digest %q, want %q for the object's token", step, digest, want)
			}
		}
		settled("create")
		for _, token := range []string{"acc-tf-first-" + k.id, "acc-tf-second-" + k.id, ""} {
			config := base
			if token != "" {
				config = inLast(base, "  create_token = \""+token+"\"\n")
			}
			c.write(formatHCL(config))
			c.must("apply", "-auto-approve")
			settled("token " + token)
		}
		c.must("state", "rm", address)
		c.must("import", address, scopedImport(k.id))
		if k.typ == clusterType {
			want := fmt.Sprintf("%x", sha256.Sum256([]byte(fakeTags(t, k.path)[createTokenKey])))
			mustSay(t, "imported cluster ownership", c.must("state", "show", address), fmt.Sprintf("owned_create_token_digest = %q", want))
		}
		if out := c.must("plan", "-refresh=false"); strings.Contains(out, tokenDigestAttr) {
			t.Errorf("the plan after the import changes the digest:\n%s", out)
		}
		c.must("apply", "-auto-approve")
		settled("import")

		moved := strings.Replace(base, `"test" {`, `"renamed" {`, 1)
		c.write(formatHCL(moved + "\nmoved {\n  from = " + address + "\n  to   = " + k.typ + ".renamed\n}\n"))
		c.must("apply", "-auto-approve")
		address = k.typ + ".renamed"
		settled("move")

		tags := maps.Clone(fakeTags(t, k.path))
		tags[createTokenKey] = "another"
		k.changeOutside(t, tags)
		c.must("taint", address)
		c.replacesOnce(address, k.path, "apply", "-auto-approve")
		settled("replacement")
		c.must("taint", address)
		remadeOutside(t, k.typ, k.path, tags)
		c.leaves(k.path, 1, "already exists", "apply", "-auto-approve", "-refresh=false")
		requireNoManagedState(t, c)
	})
}
