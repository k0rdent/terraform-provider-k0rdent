package walkthrough

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclparse"
)

// Into sets what it has, flips the build switches, uncomments settings, and
// refuses what it can't fill.
func TestTfvarsInto(t *testing.T) {
	t.Parallel()
	shipped := "prefix = \"\" # yours\nenvironment = \"dev\"\nallowed_cidrs = []\nquota_checks = true\nbuild = {\n  network        = true  # a network\n  instance_group = false # hosts\n}\n"
	f := Tfvars{Values: map[string]any{"prefix": "ci", "allowed_cidrs": []string{"a", "b"}}, Settings: map[string]any{"quota_checks": false}}
	for _, c := range []struct {
		name    string
		f       func(Tfvars) Tfvars
		shipped string
		want    []string
		refuse  string
	}{
		{name: "as shipped", f: func(f Tfvars) Tfvars { return f },
			want: []string{`prefix = "ci"`, `environment = "dev"`, `allowed_cidrs = ["a","b"]`, "  instance_group = false # hosts", "quota_checks = false"}},
		{name: "everything", f: func(f Tfvars) Tfvars { f.Everything = true; return f },
			want: []string{"  instance_group = true  # hosts", "  network        = true  # a network"}},
		{name: "a switch off", f: func(f Tfvars) Tfvars { f.Everything, f.Build = true, map[string]bool{"network": false}; return f },
			want: []string{"  instance_group = true  # hosts", "  network        = false # a network"}},
		{name: "only the named on", f: func(f Tfvars) Tfvars { f.OnlyBuild, f.Build = true, map[string]bool{"instance_group": true}; return f },
			want: []string{"  instance_group = true  # hosts", "  network        = false # a network"}},
		{name: "no such switch", f: func(f Tfvars) Tfvars { f.Build = map[string]bool{"webhook": false}; return f }, refuse: "has no build switch webhook"},
		{name: "unfilled", shipped: "zone = \"\"\n", f: func(f Tfvars) Tfvars { return f }, refuse: "needs zone, which the test doesn't fill in"},
		{name: "empty value", f: func(f Tfvars) Tfvars { f.Values = map[string]any{"prefix": ""}; return f }, refuse: "look gave no value for prefix"},
	} {
		got, err := c.f(f).Into("full", cmp.Or(c.shipped, shipped))
		if (err != nil) != (c.refuse != "") || (err != nil && !strings.Contains(err.Error(), c.refuse)) {
			t.Errorf("%s: %v, want a refusal saying %q", c.name, err, c.refuse)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w+"\n") {
				t.Errorf("%s: filled\n%s\nwithout %q", c.name, got, w)
			}
		}
		if c.name == "as shipped" && err == nil {
			if count := strings.Count(got, "quota_checks ="); count != 1 {
				t.Errorf("generated tfvars has %d quota_checks assignments, want one:\n%s", count, got)
			}
			if _, diags := hclparse.NewParser().ParseHCL([]byte(got), "terraform.tfvars"); diags.HasErrors() {
				t.Errorf("generated tfvars is invalid: %s", diags.Error())
			}
		}
	}
}

func TestTfvarsHCLAssignments(t *testing.T) {
	t.Parallel()
	shipped := "  address_pool = \"old\"\ndescription = <<-EOT\n  old body\nEOT\n"
	vars := Tfvars{Settings: map[string]any{"address_pool": "pool-a", "description": "new body"}}
	got, err := vars.Into("hardware", shipped)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"address_pool", "description"} {
		if count := strings.Count(got, name+" ="); count != 1 {
			t.Errorf("generated tfvars has %d %s assignments, want one:\n%s", count, name, got)
		}
	}
	if strings.Contains(got, "old body") {
		t.Errorf("the replaced heredoc left its old body:\n%s", got)
	}
	if _, diags := hclparse.NewParser().ParseHCL([]byte(got), "terraform.tfvars"); diags.HasErrors() {
		t.Errorf("generated tfvars is invalid: %s\n%s", diags.Error(), got)
	}
}

func TestTfvarsOverridesOnlyTopLevelAssignments(t *testing.T) {
	t.Parallel()
	const shipped = "labels = {\nprefix = \"nested\"\nquota_checks = true\nzone = \"\"\n}\nprefix = \"default\"\n"
	vars := Tfvars{
		Values:   map[string]any{"prefix": "ci"},
		Settings: map[string]any{"quota_checks": false},
	}
	got, err := vars.Into("full", shipped)
	if err != nil {
		t.Fatal(err)
	}
	const want = "labels = {\nprefix = \"nested\"\nquota_checks = true\nzone = \"\"\n}\nprefix = \"ci\"\nquota_checks = false\n"
	if got != want {
		t.Errorf("filled tfvars:\n%s\nwant:\n%s", got, want)
	}
}

func TestTfvarsFillRequiresFileForBuildOverrides(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		vars Tfvars
	}{
		{name: "named build switch", vars: Tfvars{Build: map[string]bool{"file_store": false}}},
		{name: "everything", vars: Tfvars{Everything: true}},
		{name: "only build", vars: Tfvars{OnlyBuild: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.vars.Fill("full", t.TempDir()); !os.IsNotExist(err) {
				t.Errorf("Fill returned %v for a missing terraform.tfvars with requested build changes", err)
			}
		})
	}
	if err := (Tfvars{}).Fill("look", t.TempDir()); err != nil {
		t.Errorf("an optional missing terraform.tfvars returned %v with no requested changes", err)
	}
}

func TestWalkthroughDocsQualifyOptionalTfvars(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"../acceptance/walkthrough_runner_test.go", "../../TESTING.md"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "when no build override is requested") {
			t.Errorf("%s describes a missing terraform.tfvars as unconditionally optional", path)
		}
	}
}

func TestPick(t *testing.T) {
	t.Parallel()
	got, err := Pick([]byte(`{"cluster_types": {"value": {"r0": [], "r1": ["cpu-general", "gpu"]}},
		"organizations": {"value": ["o1 (Org)"]}, "projects": {"value": ["p0 (Zero), region r0 x", "p1 (One), region r1 y"]}}`))
	if want := (Picks{"r1", "cpu-general", "gpu", "o1", "p1"}); err != nil || got != want {
		t.Errorf("picked %+v, %v, want %+v", got, err, want)
	}
}

// Dirs puts look first and full-everything after full, and leaves out nodes/
// and anything without a main.tf.
func TestDirs(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "provider [release]")
	for _, d := range []string{"network", "look", "full", "nodes", "cluster"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, d, "main.tf"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := Dirs(root)
	if want := []string{"look", "cluster", "full", "full-everything", "network"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Dirs = %q, %v, want %q", got, err, want)
	}
}

func TestDirsIncludesLinkedExamples(t *testing.T) {
	t.Parallel()
	root, target := t.TempDir(), t.TempDir()
	main := filepath.Join(target, "main.tf")
	if err := os.WriteFile(main, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"linked": target,
		"file":   main,
		"broken": filepath.Join(target, "missing"),
	} {
		if err := os.Symlink(path, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Dirs(root)
	if want := []string{"look", "linked"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Dirs = %q, %v, want %q", got, err, want)
	}
}
