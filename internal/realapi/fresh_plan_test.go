package realapi

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const plainConfig = `resource "terraform_data" "a" {
  input            = "one"
  triggers_replace = "one"
}
output "a" {
  value = "one"
}
check "always" {
  assert {
    condition     = path.module != ""
    error_message = "no module"
  }
}
`

// Terraform's own plans: only a clean one has no faults.
func TestPlanFaultsOnTerraformsOwnPlans(t *testing.T) {
	bin, err := terraformBin()
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("Terraform is required in CI to run the plans. Install Terraform or OpenTofu and put it on PATH: %v", err)
		}
		t.Skipf("Terraform is needed to run the plans: %v", err)
	}
	const other = `{"version":4,"terraform_version":"1.15.5","serial":1,"lineage":"a","outputs":{"b":{"value":"x","type":"string"}},"resources":[]}`
	const check = `check "c" {
  data "terraform_remote_state" "s" {
    backend = "local"
    config  = { path = "${path.module}/other.json" }
  }
  assert {
    condition     = data.terraform_remote_state.s.outputs != null
    error_message = "no outputs"
  }
}
`
	const failing = "check \"c\" {\n  assert {\n    condition     = terraform_data.a.output == \"two\"\n    error_message = \"not two\"\n  }\n}\n"
	for _, tc := range []struct{ name, extra, old, changed, want string }{
		{name: "clean"},
		{name: "another check block's read", extra: check, want: "data.terraform_remote_state.s plans read"},
		{name: "failed check", extra: failing, want: "check.c is fail"},
		{"attribute", "", `input            = "one"`, `input            = "two"`, "terraform_data.a plans update"},
		{"replacement", "", `triggers_replace = "one"`, `triggers_replace = "two"`, "terraform_data.a plans delete and create"},
		{"changed output", "", `value = "one"`, `value = "two"`, "output a changes"},
		{"removed output", "", "output \"a\" {\n  value = \"one\"\n}\n", "", "output a changes"},
		{"new resource", "", "output \"a\" {\n  value = \"one\"\n}\n", "resource \"terraform_data\" \"b\" {}\noutput \"a\" {\n  value = \"one\"\n}\n", "terraform_data.b plans create"},
		{"move", "", `resource "terraform_data" "a"`, "moved {\n  from = terraform_data.a\n  to   = terraform_data.b\n}\nresource \"terraform_data\" \"b\"", "moved from terraform_data.a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, run := t.TempDir(), t.TempDir()
			environment := env(map[string]string{"CHECKPOINT_DISABLE": "1", "TF_DATA_DIR": filepath.Join(run, "tfdata")})
			tf := func(args ...string) {
				cmd := exec.Command(bin.Path(), args...)
				cmd.Dir, cmd.Env = dir, environment
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", args[0], err, out)
				}
			}
			config := plainConfig + tc.extra
			write(t, filepath.Join(dir, "main.tf"), config)
			write(t, filepath.Join(dir, "other.json"), other)
			tf("init", "-input=false")
			tf("apply", "-auto-approve", "-input=false")
			if tc.old != "" {
				changed := strings.Replace(config, tc.old, tc.changed, 1)
				if changed == config {
					t.Fatal("the change isn't in the configuration")
				}
				write(t, filepath.Join(dir, "main.tf"), changed)
			}
			plan := exec.Command(bin.Path(), "plan", "-input=false", "-out=x.tfplan")
			plan.Dir, plan.Env = dir, environment
			if raw, err := plan.CombinedOutput(); err != nil {
				t.Fatalf("plan: %v\n%s", err, raw)
			}
			show := exec.Command(bin.Path(), "show", "-json", "x.tfplan")
			show.Dir, show.Env = dir, environment
			raw, err := show.Output()
			if err != nil {
				t.Fatal(err)
			}
			faults, _ := planFaults(raw, false)
			said := strings.Join(faults, ", ")
			if (said == "") != (tc.want == "") || !strings.Contains(said, tc.want) {
				t.Errorf("faults %q, want %q", said, tc.want)
			}
		})
	}
}

func jsonObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%v is no object", value)
	}
	return object
}

// claimPlanJSON is the plan of a bound claim and a running pod, after edit.
func claimPlanJSON(t *testing.T, edit func(plan map[string]any)) []byte {
	t.Helper()
	probe := func(address string) map[string]any {
		return map[string]any{"address": "data." + address, "mode": "data", "action_reason": "read_because_check_nested",
			"change": map[string]any{"actions": []any{"read"}}}
	}
	check := func(name string) map[string]any {
		return map[string]any{"address": map[string]any{"to_display": name}, "status": "pass"}
	}
	noOp := func(address string) map[string]any {
		return map[string]any{"address": address, "mode": "managed", "change": map[string]any{"actions": []any{"no-op"}}}
	}
	plan := map[string]any{"complete": true, "errored": false,
		"resource_changes": []any{noOp("k0rdent_kubernetes_cluster.this[0]"), noOp(claimAddress), noOp(podAddress), probe(claimAddress), probe(podAddress)},
		"output_changes":   map[string]any{"claim": map[string]any{"actions": []any{"no-op"}}},
		"checks":           []any{check(claimCheck), check(podCheck), check("k0rdent_kubernetes_cluster.this")}}
	if edit != nil {
		edit(plan)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPlanFaultsSeparatesTheClaim(t *testing.T) {
	list := func(plan map[string]any, key string, i int) map[string]any {
		items, ok := plan[key].([]any)
		if !ok {
			t.Fatalf("%s is no list", key)
		}
		return jsonObject(t, items[i])
	}
	change := func(plan map[string]any, i int) map[string]any {
		return jsonObject(t, list(plan, "resource_changes", i)["change"])
	}
	drift := func(address string, before, after map[string]any) map[string]any {
		return map[string]any{"address": address, "mode": "managed", "change": map[string]any{"actions": []any{"update"}, "before": before, "after": after}}
	}
	pod := func(version string, node, annotations any, containers ...any) map[string]any {
		return map[string]any{"id": "x", "metadata": []any{map[string]any{"resource_version": version, "annotations": annotations}},
			"spec": []any{map[string]any{"node_name": node, "container": containers}}}
	}
	podDrift := func(before, after map[string]any) func(map[string]any) {
		return func(p map[string]any) { p["resource_drift"] = []any{drift(podAddress, before, after)} }
	}
	for _, tc := range []struct {
		name        string
		edit        func(plan map[string]any)
		pool, claim string
	}{
		{name: "clean"},
		{name: "pod settles", edit: podDrift(pod("1", "n", nil, "a"), pod("2", "n", map[string]any{}, "a"))},
		{name: "pod gets its node", edit: podDrift(pod("1", "", nil, "a"), pod("2", "n", nil, "a"))},
		{"pod moves", podDrift(pod("1", "n", nil, "a"), pod("2", "m", nil, "a")), "", "spec[0].node_name"},
		{"pod loses its node", podDrift(pod("1", "n", nil, "a"), pod("2", "", nil, "a")), "", "spec[0].node_name"},
		{"pod gains an empty annotation", podDrift(pod("1", "n", map[string]any{}, "a"), pod("1", "n", map[string]any{"on": ""}, "a")), "", "metadata[0].annotations.on (key)"},
		{"annotations become a string", podDrift(pod("1", "n", nil, "a"), pod("1", "n", "", "a")), "", "metadata[0].annotations"},
		{"an empty list elsewhere", podDrift(pod("1", "n", nil), map[string]any{"id": nil, "metadata": pod("1", "n", nil)["metadata"], "spec": pod("1", "n", nil)["spec"]}), "", "id"},
		{"pod gains a container", podDrift(pod("1", "n", nil, "a"), pod("1", "n", nil, "a", "b")), "", "drifted in spec[0].container"},
		{"claim deleted by hand", func(p map[string]any) {
			gone := drift(claimAddress, pod("1", "n", nil), nil)
			jsonObject(t, gone["change"])["actions"] = []any{"delete"}
			p["resource_drift"] = []any{gone}
		}, "", "drifted in"},
		{"cluster drift", func(p map[string]any) {
			p["resource_drift"] = []any{drift("k0rdent_kubernetes_cluster.this[0]", map[string]any{"uid": "a"}, map[string]any{"uid": "b"})}
		}, "drifted in uid", ""},
		{"cluster update", func(p map[string]any) { change(p, 0)["actions"] = []any{"update"} }, "plans update", ""},
		{"claim replaced", func(p map[string]any) { change(p, 1)["actions"] = []any{"delete", "create"} }, "", "plans delete and create"},
		{"import", func(p map[string]any) { change(p, 0)["importing"] = map[string]any{"id": "x"} }, "with an import", ""},
		{"move", func(p map[string]any) { list(p, "resource_changes", 0)["previous_address"] = "old" }, "moved from old", ""},
		{"probe read for another reason", func(p map[string]any) {
			list(p, "resource_changes", 3)["action_reason"] = "read_because_config_unknown"
		}, "", "plans read"},
		{"output", func(p map[string]any) {
			p["output_changes"] = map[string]any{"claim": map[string]any{"actions": []any{"update"}}}
		}, "output claim changes", ""},
		{"pod stopped", func(p map[string]any) { list(p, "checks", 1)["status"] = "fail" }, "", "check.pod_running is fail"},
		{"another check unknown", func(p map[string]any) { list(p, "checks", 2)["status"] = "unknown" }, "is unknown", ""},
		{"no check results", func(p map[string]any) { p["checks"] = nil }, "has no check results", "check.claim_bound isn't in the plan"},
		{"deferred", func(p map[string]any) { p["deferred_changes"] = []any{map[string]any{}} }, "isn't complete", ""},
		{"incomplete", func(p map[string]any) { p["complete"] = false }, "isn't complete", ""},
		{"errored", func(p map[string]any) { p["errored"] = true }, "isn't complete", ""},
		{"action", func(p map[string]any) { p["action_invocations"] = []any{map[string]any{}} }, "invokes actions", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, claim := planFaults(claimPlanJSON(t, tc.edit), true)
			for part, got := range map[string][]string{tc.pool: pool, tc.claim: claim} {
				if (part == "") != (len(got) == 0) && tc.pool != tc.claim || !strings.Contains(strings.Join(got, ", "), part) {
					t.Errorf("pool faults %q and claim faults %q, want %q and %q", pool, claim, tc.pool, tc.claim)
				}
			}
			if tc.pool == "" && tc.claim == "" && len(pool)+len(claim) > 0 {
				t.Errorf("a clean plan has faults %q %q", pool, claim)
			}
		})
	}
	if pool, claim := planFaults([]byte("not JSON"), true); len(pool) == 0 || len(claim) != 0 {
		t.Errorf("an unreadable plan gave %q and %q", pool, claim)
	}
	if _, claim := planFaults([]byte(`{}`), true); !slices.ContainsFunc(claim, func(s string) bool { return strings.HasPrefix(s, podAddress) }) {
		t.Errorf("an empty plan passed for the claim: %q", claim)
	}
}
