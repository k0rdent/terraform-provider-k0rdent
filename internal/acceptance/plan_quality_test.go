package acceptance

import (
	"bytes"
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

const budgetPath = "../../ci/unknown-budget.json"

// TestAccPlan_Quality holds two promises the walkthrough makes, for every
// directory but nodes/, as make plan-quality does. After each apply, normal
// and refresh-only plans find no drift, resource action or output change. The
// first plan of each directory, and in full/ a plan that changes one
// display_name and one that edits one security group rule, are held to
// ci/unknown-budget.json. UNKNOWN_BUDGET_WRITE=1 rewrites the budget from the
// plans instead, keeping the reasons written, and PLAN_QUALITY_KEEP=<directory>
// keeps the plans' JSON, to read what went over.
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
	plans := map[string]*tfjson.Plan{}
	for _, name := range []string{"cluster", "cluster-own-project", "network", "full", "full-everything"} {
		step(t, name, func(t *testing.T) {
			w := copyWalkthrough(t, root, name, work, env)
			w.fill(readerTfvars(name, "ci", sshKey, pick))
			apply := func(scenario string, oneUpdate bool) {
				out := w.run("plan", "-input=false", "-out=plan.bin")
				var raw json.RawMessage
				w.decode(&raw, "show", "-json", "plan.bin")
				plans[scenario] = new(tfjson.Plan)
				if jsonErr := json.Unmarshal(raw, plans[scenario]); jsonErr != nil {
					t.Fatal(jsonErr)
				}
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
					requireKnownMetadataPlan(t, scenario, plans[scenario])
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
	report, err := checkBudget(budgetPath, plans, os.Getenv("UNKNOWN_BUDGET_WRITE") == "1")
	t.Log(report)
	if err != nil {
		t.Fatal(err)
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
	data := p.PriorState != nil && p.PriorState.Values != nil && slices.ContainsFunc(p.PriorState.Values.RootModule.Resources,
		func(r *tfjson.StateResource) bool { return r.Mode == tfjson.DataResourceMode })
	if exit2 && !data && len(found) == 0 {
		found = append(found, "exit 2 with no data source and nothing reported")
	}
	return found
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

// unknownBudget is ci/unknown-budget.json: per plan and resource type, how
// many values the plan may show as known after apply, and why each path
// can't be known at plan.
type unknownBudget struct {
	About     []string                   `json:"about"`
	Scenarios map[string]*budgetScenario `json:"scenarios"`
}

type budgetScenario struct {
	Plan string `json:"plan"`
	// Changed is the one address a change plan changes. Every unknown outside
	// it is called out, since a change to one resource shouldn't leave another
	// unsure.
	Changed   string                     `json:"changed,omitempty"`
	Resources map[string]*budgetResource `json:"resources"`
}

// budgetResource is one resource type in one plan: the unknown leaf values
// across its addresses, and each unknown path, with list indexes as [*].
type budgetResource struct {
	Count   int               `json:"count"`
	Unknown map[string]string `json:"unknown"`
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

// budgetFindings each fail the check, but outside: a change plan's unknowns
// outside the one resource it changes, which the budget lists with a reason,
// printed on every run so nobody takes them for normal.
type budgetFindings struct{ over, under, unexplained, outside []string }

// compareBudget holds one plan's unknowns to its budget.
func compareBudget(name string, want *budgetScenario, found map[string][]unknownLeaf) (f budgetFindings) {
	for _, t := range unionKeys(want.Resources, found) {
		budget := want.Resources[t]
		if budget == nil {
			budget = &budgetResource{}
		}
		leaves, seen := found[t], map[string]bool{}
		var at []string
		for _, l := range leaves {
			seen[l.norm] = true
			at = append(at, l.addr+"."+l.path)
			if _, listed := budget.Unknown[l.norm]; !listed {
				f.over = append(f.over, fmt.Sprintf("%s: %s.%s is known after apply, and the budget doesn't list %s %s", name, l.addr, l.path, t, l.norm))
			}
		}
		if len(leaves) > budget.Count {
			f.over = append(f.over, fmt.Sprintf("%s: %s has %d values known after apply, budget %d:\n      %s",
				name, t, len(leaves), budget.Count, strings.Join(at, "\n      ")))
		}
		if len(leaves) < budget.Count {
			f.under = append(f.under, fmt.Sprintf("%s: %s has %d values known after apply, budget %d. Lower the budget", name, t, len(leaves), budget.Count))
		}
		for _, p := range slices.Sorted(maps.Keys(budget.Unknown)) {
			if !seen[p] {
				f.under = append(f.under, fmt.Sprintf("%s: %s %s is known at plan now. Take it out of the budget", name, t, p))
			}
			if strings.TrimSpace(budget.Unknown[p]) == "" {
				f.unexplained = append(f.unexplained, fmt.Sprintf("%s: %s %s has no reason. Say why it can't be known at plan", name, t, p))
			}
		}
		if want.Changed == "" {
			continue
		}
		// One line per address, since a deferred data source is unknown in every attribute.
		var addrs []string
		byAddr := map[string][]string{}
		for _, l := range leaves {
			if l.addr != want.Changed {
				if _, ok := byAddr[l.addr]; !ok {
					addrs = append(addrs, l.addr)
				}
				byAddr[l.addr] = append(byAddr[l.addr], l.path)
			}
		}
		for _, a := range addrs {
			f.outside = append(f.outside, fmt.Sprintf("%s: %s, %d known after apply outside %s: %s", name, a, len(byAddr[a]), want.Changed, strings.Join(byAddr[a], ", ")))
		}
	}
	return f
}

// checkBudget holds plans, by scenario, to the budget at path, or with write
// rewrites its counts and paths from them, keeping every reason written. A
// new path gets an empty reason, which the check refuses, so somebody says
// why.
func checkBudget(path string, plans map[string]*tfjson.Plan, write bool) (string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the tree's own budget
	if err != nil {
		return "", err
	}
	var b unknownBudget
	if err = json.Unmarshal(raw, &b); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	var all budgetFindings
	var report []string
	for _, name := range unionKeys(b.Scenarios, plans) {
		s, p := b.Scenarios[name], plans[name]
		var found map[string][]unknownLeaf
		if p != nil {
			found = unknowns(p)
		}
		switch {
		case p == nil:
			all.over = append(all.over, name+": the budget has it and no plan was made for it")
		case s == nil && !write:
			all.over = append(all.over, name+": a plan was made for it and the budget doesn't have it")
		case write:
			if s == nil {
				s = &budgetScenario{Plan: "say which plan this is"}
				b.Scenarios[name] = s
			}
			fresh := map[string]*budgetResource{}
			for t, leaves := range found {
				r := &budgetResource{Count: len(leaves), Unknown: map[string]string{}}
				for _, l := range leaves {
					r.Unknown[l.norm] = ""
					if old := s.Resources[t]; old != nil {
						r.Unknown[l.norm] = old.Unknown[l.norm]
					}
				}
				fresh[t] = r
			}
			s.Resources = fresh
		default:
			g := compareBudget(name, s, found)
			all.over, all.under = append(all.over, g.over...), append(all.under, g.under...)
			all.unexplained, all.outside = append(all.unexplained, g.unexplained...), append(all.outside, g.outside...)
			var counts []string
			total := 0
			for t, leaves := range found {
				counts, total = append(counts, fmt.Sprintf("%s %d", t, len(leaves))), total+len(leaves)
			}
			slices.Sort(counts)
			report = append(report, fmt.Sprintf("%-28s %d unknown: %s", name, total, strings.Join(counts, ", ")))
		}
	}
	if write {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err = enc.Encode(b); err == nil {
			err = os.WriteFile(path, buf.Bytes(), 0o600)
		}
		return "wrote " + path + ". Give every new path a reason before committing it.", err
	}
	if len(all.outside) > 0 {
		report = append(report, "unknown outside the resource a change plan changes, each listed in the budget with why:\n  "+strings.Join(all.outside, "\n  "))
	}
	var msg []string
	for _, part := range []struct {
		head  string
		lines []string
	}{
		{"over the budget", all.over},
		{"under the budget, so lower it with `make unknown-budget-update`", all.under},
		{"in the budget without a reason, in " + path, all.unexplained},
	} {
		if len(part.lines) > 0 {
			msg = append(msg, part.head+":\n  "+strings.Join(part.lines, "\n  "))
		}
	}
	if len(msg) > 0 {
		return strings.Join(report, "\n"), errors.New(strings.Join(msg, "\n"))
	}
	return strings.Join(append(report, "every plan is within the budget in "+path), "\n"), nil
}

// budgetPlan is a cut-down `show -json`: a create with two unknowns, one
// inside a list, a data source read during the apply, a no-op and a delete,
// which count for nothing.
const budgetPlan = `{"format_version": "1.2", "resource_changes": [
  {"address": "x_net.a", "mode": "managed", "type": "x_net",
   "change": {"actions": ["create"], "after_unknown": {"id": true, "name": false, "subnets": [{"cidr": true}, {"cidr": false}]}}},
  {"address": "data.x_vpc.b", "mode": "data", "type": "x_vpc",
   "change": {"actions": ["read"], "after_unknown": {"self_link": true}}},
  {"address": "x_net.same", "mode": "managed", "type": "x_net",
   "change": {"actions": ["no-op"], "after_unknown": {"id": true}}},
  {"address": "x_net.gone", "mode": "managed", "type": "x_net",
   "change": {"actions": ["delete"], "after_unknown": {"id": true}}}
]}`

func parsePlan(t *testing.T, s string) *tfjson.Plan {
	t.Helper()
	var p tfjson.Plan
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func exactBudget() map[string]*budgetResource {
	return map[string]*budgetResource{
		"x_net":      {Count: 2, Unknown: map[string]string{"id": "assigned", "subnets[*].cidr": "allocated"}},
		"data.x_vpc": {Count: 1, Unknown: map[string]string{"self_link": "read during the apply"}},
	}
}

func TestUnknownBudget(t *testing.T) {
	t.Parallel()
	found := unknowns(parsePlan(t, budgetPlan))
	var got []string
	for _, l := range found["x_net"] {
		got = append(got, l.addr+" "+l.path+" "+l.norm)
	}
	if want := "x_net.a id id,x_net.a subnets[0].cidr subnets[*].cidr"; strings.Join(got, ",") != want || len(found["data.x_vpc"]) != 1 {
		t.Errorf("leaves %q and %d of data.x_vpc, want %q and 1: the no-op and the delete count for nothing", got, len(found["data.x_vpc"]), want)
	}
	for _, c := range []struct {
		name    string
		edit    func(map[string]*budgetResource)
		changed string
		over    []string
		under   []string
		other   string
	}{
		{name: "exact", edit: func(map[string]*budgetResource) {}},
		{name: "over", edit: func(r map[string]*budgetResource) {
			r["x_net"] = &budgetResource{Count: 1, Unknown: map[string]string{"id": "assigned"}}
		}, over: []string{
			"s: x_net.a.subnets[0].cidr is known after apply, and the budget doesn't list x_net subnets[*].cidr",
			"s: x_net has 2 values known after apply, budget 1",
		}},
		{name: "under", edit: func(r map[string]*budgetResource) {
			r["x_net"] = &budgetResource{Count: 3, Unknown: map[string]string{"id": "a", "subnets[*].cidr": "b", "name": "c"}}
		}, under: []string{
			"s: x_net has 2 values known after apply, budget 3. Lower the budget",
			"s: x_net name is known at plan now. Take it out of the budget",
		}},
		{name: "no reason", edit: func(r map[string]*budgetResource) { r["x_net"].Unknown["id"] = " " }, other: "x_net id has no reason"},
		{name: "outside", changed: "x_net.a", edit: func(map[string]*budgetResource) {}, other: "s: data.x_vpc.b, 1 known after apply outside x_net.a: self_link"},
	} {
		r := exactBudget()
		c.edit(r)
		f := compareBudget("s", &budgetScenario{Resources: r, Changed: c.changed}, found)
		over, under, other := strings.Join(f.over, "\n"), strings.Join(f.under, "\n"), strings.Join(append(f.unexplained, f.outside...), "\n")
		for _, w := range c.over {
			if !strings.Contains(over, w) {
				t.Errorf("%s: over says %q, want %q", c.name, over, w)
			}
		}
		for _, w := range c.under {
			if !strings.Contains(under, w) {
				t.Errorf("%s: under says %q, want %q", c.name, under, w)
			}
		}
		if (c.other == "") != (other == "") || !strings.Contains(other, c.other) || (len(c.over) == 0) != (over == "") || (len(c.under) == 0) != (under == "") {
			t.Errorf("%s: found %+v", c.name, f)
		}
	}
}

func TestUnknownBudgetWriteKeepsReasons(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "budget.json")
	write := func(b unknownBudget) {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, string(raw))
	}
	write(unknownBudget{Scenarios: map[string]*budgetScenario{"s": {Plan: "test", Resources: map[string]*budgetResource{
		"x_net": {Count: 9, Unknown: map[string]string{"id": "assigned", "gone": "no longer"}},
	}}}})
	plans := map[string]*tfjson.Plan{"s": parsePlan(t, budgetPlan)}
	if _, err := checkBudget(path, plans, true); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // this test's own file
	if err != nil {
		t.Fatal(err)
	}
	var b unknownBudget
	if err = json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	got := b.Scenarios["s"].Resources["x_net"]
	if reason, ok := got.Unknown["subnets[*].cidr"]; got.Count != 2 || got.Unknown["id"] != "assigned" || len(got.Unknown) != 2 || !ok || reason != "" {
		t.Errorf("rewritten x_net %+v, want 2 paths, the reason kept and the new path's empty", got)
	}
	if _, err = checkBudget(path, plans, false); err == nil || !strings.Contains(err.Error(), "has no reason") {
		t.Errorf("a budget with an unexplained path: %v", err)
	}
	write(unknownBudget{Scenarios: map[string]*budgetScenario{"s": {Resources: exactBudget()}, "other": {}}})
	if _, err = checkBudget(path, plans, false); err == nil || !strings.Contains(err.Error(), "other: the budget has it and no plan was made for it") {
		t.Errorf("a scenario with no plan: %v", err)
	}
	write(unknownBudget{Scenarios: map[string]*budgetScenario{}})
	if _, err = checkBudget(path, plans, false); err == nil || !strings.Contains(err.Error(), "s: a plan was made for it and the budget doesn't have it") {
		t.Errorf("a plan with no scenario: %v", err)
	}
}

// A refresh-only plan finds drift, a moved output and a planned change, and
// exit 2 counts only when a data source explains it.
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
}
