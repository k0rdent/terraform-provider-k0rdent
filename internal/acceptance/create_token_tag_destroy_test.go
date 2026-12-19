package acceptance

import (
	"net/http"
	"path"
	"testing"
)

// Something other than Terraform can replace an object's whole tag map, which
// drops the create token. The delete can't tell who owns the object then, so
// it's refused, and the steps in the error have to end in a destroy.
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
		if err := patchFake(k.path, `{"tags":{"owner":"someone","terraform-provider-k0rdent/create-receipt":"`+tags["terraform-provider-k0rdent/create-receipt"]+`"}}`); err != nil {
			t.Fatal(err)
		}
		out, ok := c.run("destroy", "-auto-approve")
		if ok {
			t.Fatalf("the destroy deleted an object with no create token:\n%s", out)
		}
		mustSay(t, "the refusal", out, "the create token changed", createToken,
			"terraform state rm <address>", "terraform import <address> "+k.importID)
		if status, _, err := readFake(k.path); err != nil || status != http.StatusOK {
			t.Errorf("%s is gone after the refusal: %d %v", path.Base(k.path), status, err)
		}
		c.must("state", "rm", k.address())
		c.must("import", k.address(), k.importID)
		c.must("destroy", "-auto-approve")
	})
}
