package acceptance

import "testing"

// TestAccCreateToken_DestroyAfterTheTagIsRemoved checks destroy after another
// client replaces all tags. Destroy deletes the object with the recorded UID
// but preserves a different object with the same name even if it also lacks a
// token.
func TestAccCreateToken_DestroyAfterTheTagIsRemoved(t *testing.T) {
	fakeOnly(t, "it replaces the tags on the fake")
	t.Parallel()
	const createToken = "terraform-provider-k0rdent/create-token"
	eachTaintedKind(t, "acc-tagless", onlyKinds(networkType, securityGroupType, clusterType), func(t *testing.T, c *cliRun, k taintedKind) {
		config := k.config
		if k.typ == clusterType {
			config = inLast(config, "  create_token = \"acc-tagless-token\"\n")
		}
		c.write(config)
		c.must("apply", "-auto-approve")
		tags := fakeTags(t, k.path)
		if tags[createToken] == "" {
			t.Fatalf("the object has no create token tag: %v", tags)
		}
		tagless := map[string]string{"owner": "someone"}
		if err := patchFake(k.path, string(mustJSON(t, map[string]any{"tags": tagless}))); err != nil {
			t.Fatal(err)
		}
		c.deletesOnce(k.path)

		for _, how := range []struct{ refresh, says string }{{"-refresh=true", ""}, {"-refresh=false", "sent nothing to it"}} {
			c.must("apply", "-auto-approve")
			remadeOutside(t, k.typ, k.path, tagless)
			c.leaves(k.path, 0, how.says, "destroy", "-auto-approve", how.refresh)
			requireNoManagedState(t, c)
			removeInterruptedReplacementFromFake(t, k.path)
		}
	})
}
