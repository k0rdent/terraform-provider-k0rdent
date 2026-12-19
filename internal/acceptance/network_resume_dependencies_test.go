package acceptance

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

const (
	resumeNetworkID = "acc-network-resume-tags"
	tagConsumer     = "terraform_data.consumer"
	literalControl  = "terraform_data.control"
)

type networkResumeChange struct {
	Actions       []string
	Before, After map[string]any
	Unknown       map[string]any `json:"after_unknown"`
	Replace       [][]any        `json:"replace_paths"`
}

func networkResumePlan(t *testing.T, c *cliRun, file string) map[string]networkResumeChange {
	t.Helper()
	var plan struct {
		Resources []struct {
			Address string
			Change  networkResumeChange
		} `json:"resource_changes"`
	}
	raw, err := c.command("show", "-json", file).Output()
	if err != nil || json.Unmarshal(raw, &plan) != nil {
		t.Fatalf("couldn't read %s", file)
	}
	changes := map[string]networkResumeChange{}
	for _, r := range plan.Resources {
		changes[r.Address] = r.Change
	}
	return changes
}

func hasTeamTag(row map[string]any) bool {
	tags, ok := row["tags_all"].(map[string]any)
	return ok && len(tags) == 1 && tags["team"] == "ml"
}

// Check saved values before another refresh can fill in missing tags.
func networkResumeIDs(t *testing.T, c *cliRun, uid, phase string) map[string]string {
	t.Helper()
	var state tfjson.State
	raw, err := c.command("show", "-json").Output()
	if err != nil || json.Unmarshal(raw, &state) != nil || state.Values == nil || state.Values.RootModule == nil {
		t.Fatal("couldn't read saved state")
	}
	ids := map[string]string{}
	for _, r := range state.Values.RootModule.Resources {
		addr, a := r.Address, r.AttributeValues
		if r.Tainted || ids[addr] != "" {
			t.Fatalf("%s needs one untainted instance", addr)
		}
		id, ok := a["id"].(string)
		if !ok || id == "" {
			t.Fatalf("%s has no ID", addr)
		}
		switch addr {
		case networkType + ".test":
			if id != resumeNetworkID || a["state"] != phase || !hasTeamTag(a) || c.heldUID(addr) != uid {
				t.Fatalf("expected the original %s network with tags_all.team = ml", phase)
			}
		case tagConsumer, literalControl:
			if a["triggers_replace"] != "ml" {
				t.Fatalf("%s lost its trigger", addr)
			}
		default:
			t.Fatalf("unexpected resource %s", addr)
		}
		ids[addr] = id
	}
	if ids[networkType+".test"] == "" {
		t.Fatal("missing network")
	}
	return ids
}

func TestAccNetwork_ResumeDependencies(t *testing.T) { //nolint:paralleltest // The fake counts creates across the whole network collection.
	fakeOnly(t, countsServed)
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	c.addEnv("TF_PLUGIN_CACHE_DIR", "")
	addr := networkType + ".test"
	collection := fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks", accRegion, accProject)
	path := collection + "/" + resumeNetworkID
	creates := countRequests(t, "POST", collection)
	patches := countRequests(t, "PATCH", path)
	deletes := countRequests(t, "DELETE", path)
	network := evpnConfig(resumeNetworkID, createsSlowly)
	c.write(addLifecycleTimeout(network, `"1s"`))
	c.must("init", "-input=false")
	c.destroyOnCleanup()
	timeout := func(args ...string) {
		t.Helper()
		out, code := c.runCode(args...)
		if code != 1 || !strings.Contains(out, "network is still being created") {
			t.Fatalf("expected network create timeout, exit=%d", code)
		}
	}
	timeout("apply", "-auto-approve")
	uid := c.heldUID(addr)
	if uid == "" {
		t.Fatal("timeout left no private network UID")
	}
	c.must("untaint", addr)
	c.must("plan", "-out=short.tfplan")
	timeout("apply", "short.tfplan")
	networkResumeIDs(t, c, uid, "creating")

	// Both consumers start with the exact value already present in state.
	// Targeting only the literals leaves the network wait pending.
	config := addLifecycleTimeout(network, `"2m"`) + `
resource "terraform_data" "control" {
  triggers_replace = "ml"
}
resource "terraform_data" "consumer" {
  triggers_replace = %s
}
`
	c.write(fmt.Sprintf(config, `"ml"`))
	c.must("apply", "-target="+literalControl, "-target="+tagConsumer, "-auto-approve")
	before := networkResumeIDs(t, c, uid, "creating")
	c.write(fmt.Sprintf(config, addr+".tags_all.team"))
	c.must("plan", "-out=resume.tfplan")
	changes := networkResumePlan(t, c, "resume.tfplan")
	n, d, control := changes[addr], changes[tagConsumer], changes[literalControl]
	if len(changes) != 3 || strings.Join(n.Actions, ",") != "update" || n.Before["state"] != "creating" || n.Before["id"] != resumeNetworkID || !hasTeamTag(n.Before) {
		t.Fatal("expected an in-place resume with known prior tags")
	}
	for _, a := range []string{literalControl, tagConsumer} {
		if before[a] == "" || changes[a].Before["id"] != before[a] || changes[a].Before["triggers_replace"] != "ml" {
			t.Fatalf("%s wasn't seeded with the saved tag", a)
		}
	}
	for name, change := range map[string]networkResumeChange{tagConsumer: d, literalControl: control} {
		if strings.Join(change.Actions, ",") != "no-op" || len(change.Replace) != 0 {
			t.Fatalf("expected %s to keep the same tag, got %v with replacement paths %v", name, change.Actions, change.Replace)
		}
	}
	if !hasTeamTag(n.After) || n.Unknown["tags_all"] == true || d.Unknown["triggers_replace"] == true {
		t.Fatal("the saved plan lost the known team tag")
	}

	c.must("apply", "resume.tfplan")
	after := networkResumeIDs(t, c, uid, "active")
	if after[tagConsumer] != before[tagConsumer] || after[literalControl] != before[literalControl] || fakeUID(t, path) != uid {
		t.Fatal("recovery changed the network or a dependent's identity")
	}
	c.must("plan", "-detailed-exitcode", "-out=active.tfplan")
	active := networkResumePlan(t, c, "active.tfplan")
	for _, a := range []string{addr, literalControl, tagConsumer} {
		if strings.Join(active[a].Actions, ",") != "no-op" || active[a].Before["id"] != after[a] {
			t.Fatalf("%s didn't converge", a)
		}
	}
	creates(1)
	patches(0)
	deletes(0)
}
