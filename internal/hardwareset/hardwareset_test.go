package hardwareset

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var conditional = []string{Core, Recovery, Tokens, UpgradeWalkthroughs, Storage, Rest, Networks, Scale}

func TestEveryReleaseRunsEveryStep(t *testing.T) {
	t.Parallel()
	for changed, want := range map[string]Type{"go.mod": Security, "internal/provider/webhook_identity.go": Patch} {
		plan := New("v0.2.1", "v0.2.0", []string{changed})
		if plan.Type != want {
			t.Errorf("%s makes a %s release, want %s", changed, plan.Type, want)
		}
		for _, step := range slices.Concat(always, conditional) {
			for _, chosen := range order {
				if !plan.Runs(chosen, step) {
					t.Errorf("a change to %s leaves out %s from a %s release", changed, step, chosen)
				}
			}
		}
	}
}

func TestChangedPathsDecideTheTypeAndTheSteps(t *testing.T) {
	AllowSmallerSets(t)
	const schemas = "internal/provider/testdata/registered-schemas.json"
	for name, tc := range map[string]struct {
		version string
		changed []string
		want    Type
		why     string
		steps   []string
	}{
		"Go and a dependency": {"v0.2.1", []string{"go.mod", "go.sum", ".go-release-version", ".github/workflows/ci.yml",
			"CHANGELOG.md", ".changelog/12.txt", "docs/guides/release-notes.md"}, Security, "nothing but Go", nil},
		"only the records":     {"v0.2.1", []string{"ci/real-api/record.json", "ci/real-api/hardware-record.json"}, Security, "nothing but Go", nil},
		"tests and docs":       {"v0.2.1", []string{"internal/provider/cluster_scale_test.go", "README.md"}, Patch, "internal/provider/cluster_scale_test.go", nil},
		"kind only":            {"v0.2.1", []string{"internal/provider/webhook_identity.go"}, Patch, "webhook_identity.go", nil},
		"scaling":              {"v0.2.1", []string{"go.mod", "internal/provider/cluster_scale.go"}, Patch, "cluster_scale.go", []string{Scale}},
		"recovery":             {"v0.2.1", []string{"internal/provider/cluster_create_resume.go"}, Patch, "", []string{Core, Recovery, Tokens}},
		"reading":              {"v0.2.1", []string{"internal/provider/cluster_read.go"}, Patch, "", []string{UpgradeWalkthroughs}},
		"file store":           {"v0.2.1", []string{"internal/k0rdent/filestore/client.go"}, Patch, "", []string{Storage, Rest}},
		"kubeconfig":           {"v0.2.1", []string{"internal/provider/kubeconfig_relay.go"}, Patch, "", []string{Storage}},
		"instance group":       {"v0.2.1", []string{"internal/provider/instance_group_scale.go"}, Patch, "", []string{Rest}},
		"two features":         {"v0.2.1", []string{"internal/provider/instance_group_read.go"}, Patch, "", []string{UpgradeWalkthroughs, Rest}},
		"shared waiting code":  {"v0.2.1", []string{"internal/provider/wait.go"}, Patch, "", conditional},
		"the API client":       {"v0.2.1", []string{"internal/k0rdent/client.go"}, Patch, "", conditional},
		"another API version":  {"v0.2.1", []string{"ci/real-api/api-version"}, Patch, "", conditional},
		"an unknown path":      {"v0.2.1", []string{"internal/provider/new_thing.go"}, Patch, "", conditional},
		"an unknown directory": {"v0.2.1", []string{"plugin/plugin.go"}, Patch, "", conditional},
		"a schema":             {"v0.2.1", []string{"internal/provider/webhook_identity.go", schemas}, Minor, schemas, conditional},
		"saved state":          {"v0.2.1", []string{"internal/provider/testdata/state-schemas/network/v2.json"}, Minor, "state-schemas", conditional},
		"a minor version":      {"v0.3.0", []string{"go.mod"}, Minor, "v0.3.0 raises the minor version of v0.2.0", nil},
		"a major version":      {"v1.0.0", []string{schemas}, Major, "v1.0.0 raises the major version of v0.2.0", conditional},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan := New(tc.version, "v0.2.0", tc.changed)
			if plan.Type != tc.want || !strings.Contains(plan.Why, tc.why) {
				t.Errorf("got %s because %q, want %s because %q", plan.Type, plan.Why, tc.want, tc.why)
			}
			var steps []string
			for _, step := range conditional {
				if plan.Changed(step) != "" {
					steps = append(steps, step)
				}
				if runs := plan.Runs(plan.Type, step); runs != (plan.Type.AtLeast(Minor) || slices.Contains(tc.steps, step)) {
					t.Errorf("a %s release runs %s = %t", plan.Type, step, runs)
				}
				if !plan.Runs(Minor, step) {
					t.Errorf("a stricter choice leaves out %s", step)
				}
			}
			if !slices.Equal(steps, tc.steps) {
				t.Errorf("the changes need %v, want %v", steps, tc.steps)
			}
			for _, step := range []string{Preflight, Upgrade, Shared, Sweep} {
				if !plan.Runs(Security, step) {
					t.Errorf("a security release leaves out %s", step)
				}
			}
		})
	}
}

func TestADependencyChangeIsNoted(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"go.mod", "go.sum", ".go-release-version"} {
		if got := New("v0.2.1", "v0.2.0", []string{"README.md", path}).Dependency; got != path {
			t.Errorf("%s: noted %q", path, got)
		}
	}
	if got := New("v0.2.1", "v0.2.0", []string{"CHANGELOG.md"}).Dependency; got != "" {
		t.Errorf("a changelog edit counts as the dependency %s", got)
	}
}

func TestWithoutAnEarlierReleaseEveryStepRuns(t *testing.T) {
	t.Parallel()
	for _, plan := range []Plan{New("", "v0.1.0", nil), New("v0.1.0", "", nil)} {
		if plan.Type != Minor || !plan.Runs(plan.Type, Rest) {
			t.Errorf("got %+v", plan)
		}
	}
}

func TestEarlierReleasesAreFinalOnes(t *testing.T) {
	t.Parallel()
	tags := []string{"v0.1.0", "v0.2.0-rc.1", "v0.10.0", "v0.2.0", "v0.2.1", "nightly", "v0.3", "v0.3.0-rc.1", "v0.9.1"}
	for version, want := range map[string][2]string{
		"v0.1.0": {"", ""}, "v0.2.0-rc.2": {"v0.1.0", ""}, "v0.2.0": {"v0.1.0", ""}, "v0.2.1": {"v0.2.0", "v0.2.0"},
		"v0.2.2": {"v0.2.1", "v0.2.0"}, "v0.9.2": {"v0.9.1", ""}, "v0.10.1": {"v0.10.0", "v0.10.0"}, "": {"", ""}, "next": {"", ""},
	} {
		if got := [2]string{Previous(tags, version), LastFull(tags, version)}; got != want {
			t.Errorf("%q: got %v, want %v", version, got, want)
		}
	}
}

func TestReleaseTypesAreOrdered(t *testing.T) {
	t.Parallel()
	for i, a := range order {
		for j, b := range order {
			if a.AtLeast(b) != (i >= j) {
				t.Errorf("%s at least %s = %t", a, b, a.AtLeast(b))
			}
		}
		if got, err := Parse(string(a)); err != nil || got != a {
			t.Errorf("Parse(%s) = %s, %v", a, got, err)
		}
	}
	if _, err := Parse("tiny"); err == nil {
		t.Error("an unknown type was accepted")
	}
}

// TestEveryPatternNamesAFile checks for stale path rules after renames. A file
// that no longer matches a rule can default to shared code.
func TestEveryPatternNamesAFile(t *testing.T) {
	t.Parallel()
	for _, feature := range featureRules {
		for _, pattern := range feature.patterns {
			files, err := filepath.Glob("../" + pattern)
			if err != nil || len(files) == 0 {
				t.Errorf("%s names no file: %v", pattern, err)
			}
		}
	}
	for _, prefix := range outside {
		files, err := filepath.Glob("../../" + strings.TrimSuffix(prefix, "/") + "*")
		if err != nil || len(files) == 0 {
			t.Errorf("%s names nothing: %v", prefix, err)
		}
	}
}

func TestNothingInTheBinaryCountsAsOutsideIt(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("go", "list", "-deps", "-f", "{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}\n{{end}}", ".")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var files int
	for _, file := range strings.Fields(string(out)) {
		name, ok := strings.CutPrefix(file, root+"/")
		if !ok {
			continue
		}
		files++
		if under(name, outside...) || needs(name).kind == Security {
			t.Errorf("%s is in the provider binary", name)
		}
	}
	if files < 100 {
		t.Fatalf("found %d files of this module in the binary", files)
	}
}

func TestPoolMetadataNeedsHardwareNodes(t *testing.T) {
	AllowSmallerSets(t)
	for _, file := range []string{"cluster_pool_metadata.go", "cluster_pool_metadata_apply.go", "cluster_pool_metadata_plan.go", "cluster_pool_metadata_schema.go", "pool_bounds_plan.go", "cluster_update_patch.go", "cluster_state_projection.go", "cluster_create_plan.go", "cluster_write_base.go"} {
		plan := New("v0.2.1", "v0.2.0", []string{providerDirectory + file})
		if !plan.Runs(Patch, Rest) {
			t.Errorf("%s leaves out rest", file)
		}
	}
}
