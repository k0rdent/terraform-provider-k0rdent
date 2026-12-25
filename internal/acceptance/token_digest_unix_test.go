package acceptance

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"strings"
	"testing"
)

// The digest follows the object's tag through an import, a move, and a token
// added, changed and removed later, with an empty plan after each.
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
			digest, token := rowTokenDigest(t, c, address), fakeTags(t, k.path)[createTokenKey]
			if digest != fmt.Sprintf("%x", sha256.Sum256([]byte(token))) {
				t.Errorf("%s: the row holds digest %q, not the one for the object's token", step, digest)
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
		unchanged := clusterWrites(t, k.path)
		c.must("taint", address)
		if out, ok := c.run("apply", "-auto-approve"); ok {
			t.Errorf("the moved row's replacement deleted an object with another token:\n%s", out)
		}
		unchanged("the moved row's replacement")
		removeInterruptedReplacementFromFake(t, k.path)
	})
}
