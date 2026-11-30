package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// tokenTagConfig is the adopt-only guide's module with a user tag and a
// default tag. Without the token it's a cluster as a release before
// `create_token` made it: the platform holds that release's per-call token in
// the tag.
func tokenTagConfig(withToken bool) string {
	config := strings.Replace(adoptOnlyConfig(""), "  display_name      = \"acceptance\"\n",
		"  display_name      = \"acceptance\"\n  tags              = { owner = \"team-a\" }\n", 1)
	if !withToken {
		config = strings.Replace(config, "  create_token      = var.create_token\n", "", 1)
	}
	return config + fmt.Sprintf("\nprovider %q {\n  default_tags = { env = \"prod\" }\n}\n", provider.ProviderTypeName)
}

// requireTokenTags fails unless the platform holds the user tag, the default
// tag and token, and nothing else.
func requireTokenTags(t *testing.T, path, token, step string) {
	t.Helper()
	tags := fakeTags(t, path)
	if tags[createTokenKey] != token || tags["owner"] != "team-a" || tags["env"] != "prod" || len(tags) != 3 {
		t.Fatalf("the platform's tags after %s are %v, want owner team-a, env prod and the configured token", step, tags)
	}
}

// olderTokenCluster creates name the way a release without `create_token`
// did, then configures the token. It returns the run, the cluster's UID and
// the per-call token the platform holds.
func olderTokenCluster(t *testing.T, name, token string) (*cliRun, string, string) {
	t.Helper()
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	c.addEnv("TF_VAR_cluster_id", name)
	c.addEnv("TF_VAR_create_token", token)
	writeFile(t, filepath.Join(c.dir, "main.tf"), tokenTagConfig(false))
	if out, ok := planAndApply(t, c, "create.tfplan"); !ok {
		t.Fatalf("the create without a token failed:\n%s", out)
	}
	path := clusterAPIPath(name)
	uid := fakeUID(t, path)
	old := fakeTags(t, path)[createTokenKey]
	if old == "" || old == token {
		t.Fatalf("the create without a token tagged %q, want a per-call token", old)
	}
	if held := c.heldUID(clusterType + ".test"); held != uid {
		t.Fatalf("the row holds UID %q, want %q", held, uid)
	}
	writeFile(t, filepath.Join(c.dir, "main.tf"), tokenTagConfig(true))
	return c, uid, old
}

// A cluster created before `create_token` was configured carries another
// token. Configuring it plans an update, whose apply writes the configured
// token to the tag of the cluster with the held UID and keeps the user's
// tags. The next plan is empty, and an adopt-only recovery in a new state
// with the token then adopts the cluster.
func TestAccAnOlderClusterTakesTheConfiguredTokenTag(t *testing.T) {
	t.Parallel()
	const name, token = "acc-token-tag-older", "older-cluster-token"
	c, uid, _ := olderTokenCluster(t, name, token)
	path := clusterAPIPath(name)

	out, ok := c.run("plan", "-out=tag.tfplan")
	if !ok {
		t.Fatalf("the plan with the token failed:\n%s", out)
	}
	mustSay(t, "the token plan", out, "0 to add, 1 to change, 0 to destroy",
		"The cluster's create token tag will be written", "tags_all")
	if shown, readOK := c.run("show", "-json", "tag.tfplan"); !readOK || strings.Contains(shown, token) {
		t.Errorf("the token reached the saved plan:\n%s", shown)
	}
	patches := &requestCounter{method: http.MethodPatch, path: path}
	patches.start(t)()
	if out, ok = c.run("apply", "tag.tfplan"); !ok {
		t.Fatalf("the token apply failed:\n%s", out)
	}
	if n, err := fakeServed(http.MethodPatch, path); err != nil || n-patches.before != 1 {
		t.Errorf("the token apply sent %d PATCH, want one: %v", n-patches.before, err)
	}
	requireTokenTags(t, path, token, "the token apply")
	if got := fakeUID(t, path); got != uid {
		t.Fatalf("the token apply changed the UID from %s to %s", uid, got)
	}
	if shown, readOK := c.run("show", "-json"); !readOK || strings.Contains(shown, token) {
		t.Errorf("the token reached state:\n%s", shown)
	}
	if settled, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("the plan after the token apply exited %d:\n%s", code, settled)
	}

	// State lost: a new, empty state recovers the cluster by the token.
	if out, ok = c.run("state", "rm", fmt.Sprintf("%s.test[%q]", clusterType, name)); !ok {
		t.Fatalf("state rm failed:\n%s", out)
	}
	requireNoManagedResourceState(t, c)
	c.addEnv("TF_VAR_adopt_only", "true")
	unchanged := clusterWrites(t, path)
	if out, ok = planAndApply(t, c, "adopt.tfplan"); !ok {
		t.Fatalf("the adopt-only recovery refused the retagged cluster:\n%s", out)
	}
	unchanged("the adopt-only recovery")
	if held := c.heldUID(clusterType + ".test"); held != uid {
		t.Fatalf("the recovery holds UID %q, want %q", held, uid)
	}
	c.addEnv("TF_VAR_adopt_only", "false")
	if out, ok = c.run("destroy", "-auto-approve"); !ok {
		t.Fatalf("the destroy failed:\n%s", out)
	}
}

// A row with no held UID takes the UID its refresh reads, as any row does,
// and the same apply writes the token to that cluster. The plan after it is
// empty.
func TestAccARowWithoutAHeldUIDTakesTheTokenInOneApply(t *testing.T) {
	t.Parallel()
	const name, token = "acc-token-tag-unheld", "unheld-cluster-token"
	c, uid, _ := olderTokenCluster(t, name, token)
	path := clusterAPIPath(name)
	forgetHeldUID(t, c, clusterType+".test")

	patches := &requestCounter{method: http.MethodPatch, path: path}
	patches.start(t)()
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the apply without a held UID failed:\n%s", out)
	}
	if n, err := fakeServed(http.MethodPatch, path); err != nil || n-patches.before != 1 {
		t.Errorf("the apply without a held UID sent %d PATCH, want one: %v", n-patches.before, err)
	}
	requireTokenTags(t, path, token, "the apply without a held UID")
	if held := c.heldUID(clusterType + ".test"); held != uid {
		t.Fatalf("the refresh bound UID %q, want %q", held, uid)
	}
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("the plan after the token apply exited %d:\n%s", code, out)
	}
	if out, ok := c.run("destroy", "-auto-approve"); !ok {
		t.Fatalf("the destroy failed:\n%s", out)
	}
}

// A tag that already holds the configured token when the apply reads it,
// though the plan saw another, takes no write. The plan after it is empty.
func TestAccATokenTagThatMatchesAtApplySendsNoWrite(t *testing.T) {
	t.Parallel()
	const name, token = "acc-token-tag-matches", "matching-cluster-token"
	c, uid, _ := olderTokenCluster(t, name, token)
	path := clusterAPIPath(name)
	out, ok := c.run("plan", "-out=tag.tfplan")
	if !ok {
		t.Fatalf("the plan with the token failed:\n%s", out)
	}
	mustSay(t, "the token plan", out, "0 to add, 1 to change, 0 to destroy")
	if err := patchFake(path, fmt.Sprintf(`{"tags": {"owner": "team-a", "env": "prod", %q: %q}}`,
		createTokenKey, token)); err != nil {
		t.Fatalf("writing the token outside Terraform: %v", err)
	}

	unchanged := clusterWrites(t, path)
	if out, ok = c.run("apply", "tag.tfplan"); !ok {
		t.Fatalf("the apply over a matching tag failed:\n%s", out)
	}
	unchanged("the apply over a matching tag")
	requireTokenTags(t, path, token, "the apply over a matching tag")
	if got := fakeUID(t, path); got != uid {
		t.Fatalf("the apply changed the UID from %s to %s", uid, got)
	}
	if settled, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("the plan after the apply exited %d:\n%s", code, settled)
	}
	if out, ok = c.run("destroy", "-auto-approve"); !ok {
		t.Fatalf("the destroy failed:\n%s", out)
	}
}

// A cluster made under the name after the plan never gets the token: the
// apply's read before the write finds another UID and stops.
func TestAccTheTokenTagSkipsAClusterMadeSince(t *testing.T) {
	t.Parallel()
	const name, token = "acc-token-tag-since", "since-cluster-token"
	c, uid, _ := olderTokenCluster(t, name, token)
	path := clusterAPIPath(name)
	out, ok := c.run("plan", "-out=tag.tfplan")
	if !ok {
		t.Fatalf("the plan with the token failed:\n%s", out)
	}
	mustSay(t, "the token plan", out, "0 to add, 1 to change, 0 to destroy")

	if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
		t.Fatalf("deleting it outside Terraform: %d %s %v", status, body, err)
	}
	awaitFakeGone(t, path)
	if err := postFake("/v1/regions/us-texas-1/projects/demo/compute/clusters", fmt.Sprintf(
		`{"id": %q, "clusterType": %q, "displayName": "another tool's", "tags": {%q: "theirs"}, "nodePools": [{"id": "gpu-workers", "nodeCount": 2}]}`,
		name, clusterTypeRef, createTokenKey)); err != nil {
		t.Fatalf("another tool's create: %v", err)
	}
	awaitFakeState(t, path, "active")
	if theirs := fakeUID(t, path); theirs == uid {
		t.Fatalf("the cluster made since has the first one's UID %s", uid)
	}

	unchanged := clusterWrites(t, path)
	out, ok = c.run("apply", "tag.tfplan")
	if ok {
		t.Fatalf("the token apply went ahead on another cluster:\n%s", out)
	}
	mustSay(t, "the refused token apply", out, "Could not confirm the cluster's identity")
	unchanged("the refused token apply")
	if got := fakeTags(t, path)[createTokenKey]; got != "theirs" {
		t.Fatalf("the cluster made since has tag %q, want its own", got)
	}
}

// forgetHeldUID takes the held UID out of addr's private state, as a row
// from before UIDs were held has none.
func forgetHeldUID(t *testing.T, c *cliRun, addr string) {
	t.Helper()
	pulled, err := c.command("state", "pull").Output()
	if err != nil {
		t.Fatalf("terraform state pull: %v", err)
	}
	private := c.privateState(addr)
	delete(private, "uid")
	raw, err := json.Marshal(private)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Serial    int                          `json:"serial"`
		Resources []map[string]json.RawMessage `json:"resources"`
	}
	var whole map[string]json.RawMessage
	if err = json.Unmarshal(pulled, &st); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(pulled, &whole); err != nil {
		t.Fatal(err)
	}
	for _, res := range st.Resources {
		var typ, name string
		var instances []map[string]json.RawMessage
		if json.Unmarshal(res["type"], &typ) != nil || json.Unmarshal(res["name"], &name) != nil ||
			typ+"."+name != addr || json.Unmarshal(res["instances"], &instances) != nil || len(instances) == 0 {
			continue
		}
		instances[0]["private"] = mustJSON(t, base64.StdEncoding.EncodeToString(raw))
		res["instances"] = mustJSON(t, instances)
	}
	whole["resources"] = mustJSON(t, st.Resources)
	whole["serial"] = mustJSON(t, st.Serial+1)
	writeFile(t, filepath.Join(c.dir, "unheld.tfstate"), string(mustJSON(t, whole)))
	if out, ok := c.run("state", "push", "unheld.tfstate"); !ok {
		t.Fatalf("terraform state push:\n%s", out)
	}
	if held := c.heldUID(addr); held != "" {
		t.Fatalf("the row still holds UID %q", held)
	}
}
