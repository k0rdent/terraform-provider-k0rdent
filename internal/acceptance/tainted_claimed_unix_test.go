package acceptance

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tokenDigestAttr = "create_token_digest"

// rowTokenDigest reads the digest a row records, empty for none.
func rowTokenDigest(t *testing.T, c *cliRun, address string) string {
	t.Helper()
	digest := ""
	editStateRow(t, c, address, func(attributes map[string]json.RawMessage) {
		if raw := attributes[tokenDigestAttr]; len(raw) != 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &digest); err != nil {
				t.Fatal(err)
			}
		}
	})
	return digest
}

// mustNotHoldToken checks the whole state file, private data included.
func mustNotHoldToken(t *testing.T, c *cliRun, token string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Resources []struct {
			Instances []struct{ Private []byte }
		}
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	held := string(raw)
	for _, resource := range state.Resources {
		for _, instance := range resource.Instances {
			var private map[string][]byte
			if len(instance.Private) != 0 {
				if err := json.Unmarshal(instance.Private, &private); err != nil {
					t.Fatal(err)
				}
			}
			for _, value := range private {
				held += string(value)
			}
		}
	}
	if token == "" || strings.Contains(held, token) {
		t.Error("the state file holds the create token, or there is none")
	}
}

// TestAccTaintedReplacement_LeavesAnotherTokensObject checks a tainted
// replacement planned without private data. The row's UID lets the provider
// delete the original object even if its token changed. Another deployment's
// object with the same name must remain untouched.
func TestAccTaintedReplacement_LeavesAnotherTokensObject(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, tc := range []struct {
		name, token string
		edit        func(tags map[string]string)
	}{
		{name: "generated", edit: func(tags map[string]string) { tags[createTokenKey] = "another" }},
		{name: "durable", token: "acc-tc-durable-token", edit: func(tags map[string]string) { tags[createTokenKey] = "another" }},
		{name: "gone", edit: func(tags map[string]string) { delete(tags, createTokenKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, "acc-tc-"+tc.name, tc.token, func(t *testing.T, c *cliRun, k tagDriftKind) {
				if k.typ != securityGroupType {
					c.write(inLast(strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1), "  allow_replace = true\n"))
					c.must("apply", "-auto-approve")
				}
				tags := maps.Clone(fakeTags(t, k.path))
				mustNotHoldToken(t, c, tags[createTokenKey])
				tc.edit(tags)
				for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
					k.changeOutside(t, tags)
					c.must("taint", k.address())
					c.replacesOnce(k.address(), k.path, "apply", "-auto-approve", refresh)
					c.step("plan after the replacement", 0, "No changes", "plan", "-detailed-exitcode")
				}
				for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
					c.must("taint", k.address())
					remadeOutside(t, k.typ, k.path, tags)
					c.leaves(k.path, 1, "already exists", "apply", "-auto-approve", refresh)
					requireNoManagedState(t, c)
					removeInterruptedReplacementFromFake(t, k.path)
					c.must("apply", "-auto-approve")
				}
				c.deletesOnce(k.path)
			})
		})
	}
}

// TestAccTaintedReplacement_RowWithoutTheTokenDigest checks that an older
// cluster row without a token digest plans no changes. Refresh records the
// digest, but replacement also works without that refresh. The other resource
// types in this test have no digest.
func TestAccTaintedReplacement_RowWithoutTheTokenDigest(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	eachTagDriftKind(t, "acc-tn", "", func(t *testing.T, c *cliRun, k tagDriftKind) {
		if k.typ != securityGroupType {
			c.write(inLast(strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1), "  allow_replace = true\n"))
			c.must("apply", "-auto-approve")
		}
		drop := func() {
			editStateRow(t, c, k.address(), func(row map[string]json.RawMessage) { delete(row, tokenDigestAttr) })
		}
		recorded := rowTokenDigest(t, c, k.address())
		drop()
		for _, refresh := range []string{"-refresh=false", "-refresh=true"} {
			if out, code := c.runCode("plan", "-detailed-exitcode", refresh); code != 0 {
				t.Errorf("the plan %s isn't empty, exit %d:\n%s", refresh, code, out)
			}
		}
		c.must("apply", "-refresh-only", "-auto-approve")
		if got := rowTokenDigest(t, c, k.address()); (recorded != "") != (k.typ == clusterType) || got != recorded {
			t.Errorf("the refresh recorded digest %q, want %q", got, recorded)
		}
		drop()
		c.must("taint", k.address())
		c.replacesOnce(k.address(), k.path, "apply", "-auto-approve", "-refresh=false")
		c.deletesOnce(k.path)
	})
}
