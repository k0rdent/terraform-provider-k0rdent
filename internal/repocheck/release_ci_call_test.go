package repocheck

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const releaseCIWorkflow = "$/.github/workflows/ci.yml"

// actionlint 1.7.12 cannot resolve the $/ reference. Check the names and
// required arguments against the same-commit workflow's declarations.
func validateReleaseCICall(dispatch, ci string) error {
	var caller struct {
		Jobs map[string]struct {
			Uses    string
			With    map[string]yaml.Node
			Secrets map[string]yaml.Node
		}
	}
	if err := yaml.Unmarshal([]byte(dispatch), &caller); err != nil {
		return fmt.Errorf("release-dispatch.yml: %w", err)
	}
	call := caller.Jobs["full-ci"]
	if call.Uses != releaseCIWorkflow {
		return fmt.Errorf("release-dispatch.yml full-ci must call %s", releaseCIWorkflow)
	}

	type parameter struct{ Required bool }
	var callee struct {
		On struct {
			Call *struct {
				Inputs  map[string]parameter
				Secrets map[string]parameter
			} `yaml:"workflow_call"`
		}
	}
	if err := yaml.Unmarshal([]byte(ci), &callee); err != nil {
		return fmt.Errorf("ci.yml: %w", err)
	}
	if callee.On.Call == nil {
		return fmt.Errorf("ci.yml must declare workflow_call")
	}
	for _, args := range []struct {
		kind     string
		supplied map[string]yaml.Node
		declared map[string]parameter
	}{
		{"input", call.With, callee.On.Call.Inputs},
		{"secret", call.Secrets, callee.On.Call.Secrets},
	} {
		for name := range args.supplied {
			if _, ok := args.declared[name]; !ok {
				return fmt.Errorf("release-dispatch.yml full-ci passes unknown %s %q", args.kind, name)
			}
		}
		for name, param := range args.declared {
			if _, ok := args.supplied[name]; param.Required && !ok {
				return fmt.Errorf("release-dispatch.yml full-ci lacks required %s %q", args.kind, name)
			}
		}
	}
	return nil
}

// permissionSet is a permissions: value: a map of scopes, or read-all or
// write-all. set is false when the key is absent.
type permissionSet struct {
	set    bool
	all    string
	scopes map[string]string
}

func (p *permissionSet) UnmarshalYAML(node *yaml.Node) error {
	p.set = true
	if node.Kind == yaml.ScalarNode {
		p.all = strings.TrimSuffix(node.Value, "-all")
		if p.all != "read" && p.all != "write" {
			return fmt.Errorf("permissions: %q is neither read-all nor write-all", node.Value)
		}
		return nil
	}
	return node.Decode(&p.scopes)
}

func (p permissionSet) level(scope string) string { return cmp.Or(p.scopes[scope], p.all, "none") }

type permissionWorkflow struct {
	Permissions permissionSet
	Jobs        map[string]struct {
		Uses        string
		Permissions permissionSet
	}
}

func (w permissionWorkflow) job(name string) permissionSet {
	if own := w.Jobs[name].Permissions; own.set {
		return own
	}
	return w.Permissions
}

// callPermissionProblems compares what each job of a called workflow asks for
// with what its caller grants. GitHub refuses the whole run at startup when a
// job asks for more, and actionlint can't follow the $/ reference.
func callPermissionProblems(workflows map[string]string) ([]string, error) {
	parsed := map[string]permissionWorkflow{}
	for name, text := range workflows {
		var w permissionWorkflow
		if err := yaml.Unmarshal([]byte(text), &w); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		parsed[name] = w
	}
	var problems []string
	rank := map[string]int{"none": 0, "read": 1, "write": 2}
	for _, name := range sortedNames(parsed) {
		caller := parsed[name]
		for _, job := range sortedNames(caller.Jobs) {
			_, called, reusable := strings.Cut(caller.Jobs[job].Uses, ".github/workflows/")
			if !reusable {
				continue
			}
			at := name + " " + job
			callee, local := parsed[called]
			granted := caller.job(job)
			if !local || !granted.set {
				problems = append(problems, fmt.Sprintf("%s calls %s without a readable workflow and explicit permissions", at, caller.Jobs[job].Uses))
				continue
			}
			for _, nested := range sortedNames(callee.Jobs) {
				asked := callee.job(nested)
				if !asked.set {
					problems = append(problems, fmt.Sprintf("%s job %s declares no permissions", called, nested))
				}
				if rank[asked.all] > rank[granted.all] {
					problems = append(problems, fmt.Sprintf("%s grants no %s-all, and %s job %s asks for it", at, asked.all, called, nested))
				}
				for _, scope := range sortedNames(asked.scopes) {
					if rank[asked.level(scope)] > rank[granted.level(scope)] {
						problems = append(problems, fmt.Sprintf("%s grants %s: %s, and %s job %s asks for %s", at, scope, granted.level(scope), called, nested, asked.level(scope)))
					}
				}
			}
		}
	}
	return problems, nil
}

func sortedNames[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func TestReusableWorkflowCallsGrantNestedPermissions(t *testing.T) {
	t.Parallel()
	problems, err := callPermissionProblems(releaseSigningTestWorkflows(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 0 {
		t.Fatalf("GitHub would refuse these runs at startup:\n%s", strings.Join(problems, "\n"))
	}
}

func TestReusableWorkflowCallsRefuseMissingPermissions(t *testing.T) {
	t.Parallel()
	const callee = "on: {workflow_call: {}}\npermissions: {contents: read}\njobs:\n"
	call := func(permissions string) string {
		return "jobs:\n  gate:\n" + permissions + "    uses: $/.github/workflows/called.yml\n"
	}
	for _, tc := range []struct{ name, caller, callee, want string }{
		{"granted", call("    permissions: {contents: read, issues: write}\n"), callee + "  a: {permissions: {issues: read}}\n", ""},
		{"granted by read-all", call("    permissions: read-all\n"), callee + "  a: {permissions: {issues: read}}\n", ""},
		{"scope missing", call("    permissions: {contents: read}\n"), callee + "  lint: {permissions: {pull-requests: read}}\n", "gate grants pull-requests: none, and called.yml job lint asks for read"},
		{"level too low", call("    permissions: {contents: read}\n"), callee + "  a: {permissions: {contents: write}}\n", "asks for write"},
		{"inherited by the called job", call("    permissions: {}\n"), callee + "  a: {}\n", "grants contents: none"},
		{"inherited by the caller", "permissions: {}\n" + call(""), callee + "  a: {}\n", "grants contents: none"},
		{"write-all asked", call("    permissions: read-all\n"), callee + "  a: {permissions: write-all}\n", "asks for it"},
		{"caller leaves it to the default", call(""), callee + "  a: {}\n", "explicit permissions"},
		{"called job leaves it to the default", call("    permissions: read-all\n"), "jobs: {a: {}}\n", "job a declares no permissions"},
		{"unknown workflow", strings.Replace(call("    permissions: read-all\n"), "called.yml", "gone.yml", 1), callee + "  a: {}\n", "without a readable workflow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems, err := callPermissionProblems(map[string]string{"caller.yml": tc.caller, "called.yml": tc.callee})
			got := strings.Join(problems, "\n")
			if err != nil || (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("problems = %q %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestReleaseCICallMatchesWorkflow(t *testing.T) {
	t.Parallel()
	workflows := releaseSigningTestWorkflows(t)
	if err := validateReleaseCICall(workflows["release-dispatch.yml"], workflows["ci.yml"]); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseCICallRefusesMismatches(t *testing.T) {
	t.Parallel()
	workflows := releaseSigningTestWorkflows(t)
	dispatch, ci := workflows["release-dispatch.yml"], workflows["ci.yml"]
	const (
		withSHA = "    with:\n      release_sha: " + cbdGateTagCommit + "\n"
		call    = "  workflow_call:\n"
	)
	if !strings.Contains(dispatch, withSHA) || !strings.Contains(ci, call) {
		t.Fatal("release CI fixture has changed")
	}
	for _, tc := range []struct {
		name, dispatch, ci, want string
	}{
		{"unknown input", strings.Replace(dispatch, withSHA, withSHA+"      unexpected: true\n", 1), ci, `unknown input "unexpected"`},
		{"missing required input", strings.Replace(dispatch, withSHA, "", 1), ci, `required input "release_sha"`},
		{"unknown secret", strings.Replace(dispatch, withSHA, withSHA+"    secrets:\n      unexpected: value\n", 1), ci, `unknown secret "unexpected"`},
		{"missing required secret", dispatch, strings.Replace(ci, call, call+"    secrets:\n      needed:\n        required: true\n", 1), `required secret "needed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateReleaseCICall(tc.dispatch, tc.ci)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateReleaseCICall() = %v, want %q", err, tc.want)
			}
		})
	}
}
