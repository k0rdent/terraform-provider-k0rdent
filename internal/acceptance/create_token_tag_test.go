package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"
)

func TestAccCluster_OlderClusterTakesTheConfiguredTokenTag(t *testing.T) {
	t.Parallel()
	const token = "configured-cluster-token"
	const userTags = "  tags = { owner = \"team-a\" }\n"
	const defaults = "\nprovider \"k0rdent\" { default_tags = { env = \"prod\" } }\n"
	for _, mode := range []string{"held", "unheld", "matches-at-apply", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			name := "acc-token-tag-" + mode
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			config := importedFailed(name, "acceptance", userTags) + defaults
			tokenLine := fmt.Sprintf("  create_token = %q\n", token)
			writeConfig := c.write
			if mode == "held" {
				c.addEnv("TF_VAR_cluster_id", name)
				c.addEnv("TF_VAR_create_token", token)
				config = strings.Replace(adoptOnlyConfig(), "  create_token      = var.create_token\n", userTags, 1)
				config = strings.Replace(config, "  adopt_only = var.adopt_only", `  default_tags = { env = "prod" }
  adopt_only = var.adopt_only`, 1)
				tokenLine = "  create_token = var.create_token\n"
				writeConfig = func(config string) { writeFile(t, filepath.Join(c.dir, "main.tf"), config) }
			}
			writeConfig(string(hclwrite.Format([]byte(config))))
			c.must("apply", "-auto-approve")
			uid := assertCreateOutcome(t, c, name, "active", false)
			old := fakeTags(t, path)[createTokenKey]
			if old == "" || old == token {
				t.Fatalf("the fixture's token tag = %q, want a per-call token", old)
			}
			if mode == "unheld" {
				pushLegacyClusterState(t, c)
			}
			withToken := strings.Replace(config, userTags, tokenLine+userTags, 1)
			writeConfig(string(hclwrite.Format([]byte(withToken))))
			out := c.must("plan", "-out=tag.tfplan")
			mustSay(t, "token plan", out, "0 to add, 1 to change, 0 to destroy")
			wantToken, wantPatches, wantCode := token, 1, 0
			switch mode {
			case "matches-at-apply":
				if err := patchFake(path, fmt.Sprintf(`{"tags":{"owner":"team-a","env":"prod",%q:%q}}`, createTokenKey, token)); err != nil {
					t.Fatal(err)
				}
				wantPatches, wantCode = 0, 1
			case "replacement":
				wantToken, wantPatches, wantCode = "their-token", 0, 1
				uid = replaceSeededCluster(t, name, wantToken)
			}
			patches := countRequests(t, http.MethodPatch, path)
			out, code := c.runCode("apply", "tag.tfplan")
			if code != wantCode {
				t.Fatalf("token apply exited %d, want %d:\n%s", code, wantCode, out)
			}
			patches(wantPatches)
			if got := fakeTags(t, path)[createTokenKey]; got != wantToken {
				t.Fatalf("token tag = %q, want %q", got, wantToken)
			}
			if got := fakeUID(t, path); got != uid {
				t.Fatalf("UID = %q, want %q", got, uid)
			}
			if mode == "replacement" {
				mustSay(t, "refused token apply", out, "Could not confirm the cluster's identity")
				return
			}
			if tags := fakeTags(t, path); tags["owner"] != "team-a" || tags["env"] != "prod" || len(tags) != 3 {
				t.Fatalf("platform tags = %v, want owner, env and create token", tags)
			}
			assertClusterInstance(t, c, uid, "active", false)
			if mode == "matches-at-apply" {
				mustSay(t, "stale token plan", out, "the create token changed")
				// Restore the held tag and exercise the authorized update too.
				if err := patchFake(path, fmt.Sprintf(`{"tags":{"owner":"team-a","env":"prod",%q:%q}}`, createTokenKey, old)); err != nil {
					t.Fatal(err)
				}
				retry := countRequests(t, http.MethodPatch, path)
				c.must("apply", "-auto-approve")
				retry(1)
				assertClusterInstance(t, c, uid, "active", false)
				if fakeTags(t, path)[createTokenKey] != token {
					t.Fatal("retry did not write the configured token")
				}
			}
			c.must("plan", "-detailed-exitcode")
			if mode == "held" {
				c.must("state", "rm", fmt.Sprintf("%s.test[%q]", clusterType, name))
				requireNoManagedState(t, c)
				c.addEnv("TF_VAR_adopt_only", "true")
				unchanged := clusterWrites(t, path)
				c.must("plan", "-out=adopt.tfplan")
				c.must("apply", "adopt.tfplan")
				assertClusterInstance(t, c, uid, "active", false)
				unchanged("adopt the retagged cluster")
			}
		})
	}
}

// The fixture has one cluster. Remove all private state or just the named keys.
func pushLegacyClusterState(t *testing.T, c *cliRun, remove ...string) {
	t.Helper()
	out := c.must("state", "pull")
	var state map[string]json.RawMessage
	var resources []map[string]json.RawMessage
	var instances []map[string]json.RawMessage
	var serial int
	if json.Unmarshal([]byte(out), &state) != nil || json.Unmarshal(state["serial"], &serial) != nil ||
		json.Unmarshal(state["resources"], &resources) != nil || len(resources) != 1 ||
		json.Unmarshal(resources[0]["instances"], &instances) != nil || len(instances) != 1 {
		t.Fatalf("expected one instance and a serial in the fixture state:\n%s", out)
	}
	instance := instances[0]
	if len(remove) == 0 {
		delete(instance, "private")
	} else {
		var encoded []byte
		var private map[string]json.RawMessage
		if err := json.Unmarshal(instance["private"], &encoded); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &private); err != nil {
			t.Fatal(err)
		}
		for _, key := range remove {
			if _, ok := private[key]; !ok {
				t.Fatalf("refresh did not write %s before the legacy state conversion", key)
			}
			delete(private, key)
		}
		instance["private"] = mustJSON(t, []byte(mustJSON(t, private)))
	}
	resources[0]["instances"] = mustJSON(t, instances)
	state["resources"] = mustJSON(t, resources)
	state["serial"] = mustJSON(t, serial+1)
	writeFile(t, filepath.Join(c.dir, "legacy.tfstate"), string(mustJSON(t, state)))
	c.must("state", "push", "legacy.tfstate")
}
