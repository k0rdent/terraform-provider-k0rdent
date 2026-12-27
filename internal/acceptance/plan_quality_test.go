package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

// TestAccPlan_Quality holds two promises the walkthrough makes, for every
// directory but nodes/, as make plan-quality does. After each apply, normal
// and refresh-only plans find no drift, resource action or output change. The
// full walkthrough also tests two in-place metadata changes. Set
// PLAN_QUALITY_KEEP=<directory> to retain the JSON plans for inspection.
func TestAccPlan_Quality(t *testing.T) { //nolint:paralleltest // look/ lists everything the shared fake holds
	if !againstFake(t) {
		return
	}
	root, err := filepath.Abs("../../examples/walkthrough")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	env, _ := walkthroughShell(t, root, work)
	pick := pickLook(copyWalkthrough(t, root, "look", work, env))
	sshKey, secret := walkthroughSecrets(t)
	env = append(env, secret)
	for _, name := range []string{"cluster", "cluster-own-project", "network", "full", "full-everything"} {
		step(t, name, func(t *testing.T) {
			w := copyWalkthrough(t, root, name, work, env)
			w.fill(readerTfvars(name, "ci", sshKey, pick))
			apply := func(scenario string, oneUpdate bool) {
				out := w.run("plan", "-input=false", "-out=plan.bin")
				var raw json.RawMessage
				w.decode(&raw, "show", "-json", "plan.bin")
				if dir := os.Getenv("PLAN_QUALITY_KEEP"); dir != "" {
					if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
						t.Fatal(mkErr)
					}
					writeFile(t, filepath.Join(dir, scenario+".json"), string(raw))
				}
				if oneUpdate {
					if !strings.Contains(out, "Plan: 0 to add, 1 to change, 0 to destroy.") {
						t.Fatalf("%s: the plan isn't one update in place:\n%s", scenario, out)
					}
					requireKnownMetadataPlan(t, scenario, parsePlan(t, string(raw)))
				}
				w.run("apply", "-auto-approve", "-input=false", "plan.bin")
				w.replansClean("after " + scenario)
			}
			apply(name, false)
			if strings.HasPrefix(name, "full") {
				// Renaming the cluster replaces no VPC peering. Its pending change
				// defers every data source that depends on it to the apply, so
				// remote_vpc takes the hosts' VPC id from the instance group.
				w.rename(clusterType + ".this")
				apply(name+"-change", true)
				w.edit("main.tf", func(s string) (string, error) {
					const rule = `{ name = "https", protocol = "tcp", port = "443" }`
					if strings.Count(s, rule) != 1 {
						return "", errors.New("no egress rule to edit")
					}
					return strings.Replace(s, rule, strings.Replace(rule, `"443"`, `"8443"`, 1), 1), nil
				})
				apply(name+"-rule-change", true)
			}
			w.run("destroy", "-auto-approve", "-input=false")
		})
	}
}

// rename appends ", changed" to the display_name of the resource at address.
func (w walkthroughDir) rename(address string) {
	w.t.Helper()
	typ, name, _ := strings.Cut(address, ".")
	w.edit("main.tf", func(s string) (string, error) {
		start := strings.Index(s, fmt.Sprintf("resource %q %q {", typ, name))
		m := displayName.FindStringSubmatchIndex(s[max(start, 0):])
		if start < 0 || m == nil {
			return "", fmt.Errorf("no display_name on %s to change", address)
		}
		at := start + m[4]
		return s[:at] + `"${` + s[at:start+m[5]] + `}, changed"` + s[start+m[5]:], nil
	})
}

var displayName = regexp.MustCompile(`(?m)^(  display_name += )(.+)$`)

func (w walkthroughDir) replansClean(when string) {
	w.t.Helper()
	w.checkCleanPlan(when, "normal")
	w.checkCleanPlan(when, "refresh-only", "-refresh-only")
}

func (w walkthroughDir) checkCleanPlan(when, mode string, opts ...string) {
	w.t.Helper()
	args := append([]string{"plan", "-detailed-exitcode", "-input=false", "-out=replan.bin"}, opts...)
	_, err := w.try(args...)
	var exit *exec.ExitError
	two := errors.As(err, &exit) && exit.ExitCode() == 2
	if err != nil && !two {
		w.t.Fatalf("%s: the %s plan %s failed: %v", w.name, mode, when, err)
	}
	if found := refreshFindings(w.plan("replan.bin"), two); len(found) > 0 {
		w.t.Fatalf("%s: the %s plan %s found:\n%s", w.name, mode, when, strings.Join(found, "\n"))
	}
	if two && mode == "normal" {
		w.t.Fatalf("%s: the normal plan %s exited 2 with nothing reported", w.name, when)
	}
}

// refreshFindings is every drifted attribute, moved output and planned change
// in a refresh-only plan. Terraform 1.16 exits 2 from -detailed-exitcode on a
// refresh-only plan of any configuration with a data source, even when it
// reports no changes, so only a configuration without one has to exit 0.
func refreshFindings(p *tfjson.Plan, exit2 bool) []string {
	var found []string
	for _, d := range p.ResourceDrift {
		before, after := asObject(d.Change.Before), asObject(d.Change.After)
		var moved []string
		for _, k := range unionKeys(before, after) {
			if !reflect.DeepEqual(before[k], after[k]) {
				moved = append(moved, fmt.Sprintf("%s: %v to %v", k, before[k], after[k]))
			}
		}
		if len(moved) == 0 {
			moved = []string{"(the object)"}
		}
		for _, m := range moved {
			found = append(found, "drift: "+d.Address+"."+m)
		}
	}
	found = append(found, plannedFindings(p)...)
	if !exit2 {
		return found
	}
	data := p.PriorState != nil && p.PriorState.Values != nil && moduleHasDataResource(p.PriorState.Values.RootModule)
	if !data && len(found) == 0 {
		found = append(found, "exit 2 with no data source and nothing reported")
	}
	return found
}

func moduleHasDataResource(module *tfjson.StateModule) bool {
	if module == nil {
		return false
	}
	if slices.ContainsFunc(module.Resources, func(r *tfjson.StateResource) bool { return r.Mode == tfjson.DataResourceMode }) {
		return true
	}
	return slices.ContainsFunc(module.ChildModules, moduleHasDataResource)
}

func unionKeys[A, B any](a map[string]A, b map[string]B) []string {
	keys := slices.Collect(maps.Keys(a))
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// unknownLeaf is one unknown value: <type>.this, subnets["nodes"].id as the
// plan has it, and that with list indexes as [*].
type unknownLeaf struct{ addr, path, norm string }

// unknowns is every unknown leaf in a plan's changes, by type, with data
// sources as data.<type>. A no-op or a delete counts for nothing.
func unknowns(p *tfjson.Plan) map[string][]unknownLeaf {
	out := map[string][]unknownLeaf{}
	for _, rc := range p.ResourceChanges {
		if rc.Change.Actions.NoOp() || rc.Change.Actions.Delete() {
			continue
		}
		t := rc.Type
		if rc.Mode == tfjson.DataResourceMode {
			t = "data." + t
		}
		if _, ok := out[t]; !ok {
			out[t] = nil
		}
		walkUnknown(rc.Change.AfterUnknown, "", "", func(path, norm string) {
			out[t] = append(out[t], unknownLeaf{addr: rc.Address, path: path, norm: norm})
		})
	}
	return out
}

// walkUnknown calls found for each true in an after_unknown structure. A
// whole block or collection that's unknown is one true, and one leaf.
func walkUnknown(v any, path, norm string, found func(path, norm string)) {
	switch v := v.(type) {
	case bool:
		if v {
			found(strings.TrimPrefix(path, "."), strings.TrimPrefix(norm, "."))
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			walkUnknown(v[k], path+"."+k, norm+"."+k, found)
		}
	case []any:
		for i, e := range v {
			walkUnknown(e, path+"["+strconv.Itoa(i)+"]", norm+"[*]", found)
		}
	}
}

func parsePlan(t *testing.T, s string) *tfjson.Plan {
	t.Helper()
	var p tfjson.Plan
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestRefreshFindings(t *testing.T) {
	t.Parallel()
	data := `"prior_state": {"format_version": "1.0", "values": {"root_module": {"resources": [{"address": "data.x.y", "mode": "data", "type": "x", "name": "y"}]}}}`
	for plan, want := range map[string]string{
		`{"format_version": "1.2"}`:               "",
		`{"format_version": "1.2", ` + data + `}`: "",
		`{"format_version": "1.2", "resource_drift": [{"address": "x.a", "change": {"actions": ["update"], "before": {"n": 1}, "after": {"n": 2}}}]}`: "drift: x.a.n: 1 to 2",
		`{"format_version": "1.2", "resource_drift": [{"address": "x.a", "change": {"actions": ["update"], "before": {}, "after": {}}}]}`:             "drift: x.a.(the object)",
		`{"format_version": "1.2", "output_changes": {"o": {"actions": ["update"]}}}`:                                                                 "output.o update",
		`{"format_version": "1.2", "resource_changes": [{"address": "x.a", "change": {"actions": ["delete"]}}]}`:                                      "x.a delete",
	} {
		got := strings.Join(refreshFindings(parsePlan(t, plan), false), "\n")
		exit2 := strings.Join(refreshFindings(parsePlan(t, plan), true), "\n")
		switch {
		case got != want:
			t.Errorf("%s: found %q, want %q", plan, got, want)
		case want == "" && strings.Contains(plan, "prior_state") && exit2 != "":
			t.Errorf("%s: exit 2 with a data source found %q", plan, exit2)
		case want == "" && !strings.Contains(plan, "prior_state") && exit2 != "exit 2 with no data source and nothing reported":
			t.Errorf("%s: exit 2 with no data source found %q", plan, exit2)
		}
	}

	outputsOnly := parsePlan(t, `{"format_version":"1.2","prior_state":{"format_version":"1.0","values":{"outputs":{"ready":{"value":true}}}}}`)
	if got := refreshFindings(outputsOnly, false); len(got) != 0 {
		t.Errorf("outputs-only prior state with exit 0 found %q", got)
	}
	if got := refreshFindings(outputsOnly, true); !slices.Equal(got, []string{"exit 2 with no data source and nothing reported"}) {
		t.Errorf("outputs-only prior state with exit 2 found %q", got)
	}
	childData := parsePlan(t, `{"format_version":"1.2","prior_state":{"format_version":"1.0","values":{"root_module":{"child_modules":[{"resources":[{"address":"data.x.y","mode":"data","type":"x","name":"y"}]}]}}}}`)
	if got := refreshFindings(childData, true); len(got) != 0 {
		t.Errorf("unchanged exit-2 plan with a child-module data source found %q", got)
	}
}
