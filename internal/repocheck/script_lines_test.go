package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDocsCheckFailsWhenGenerationFails(t *testing.T) {
	bin := t.TempDir()
	generator := filepath.Join(bin, "tfplugindocs")
	if err := os.WriteFile(generator, []byte("#!/bin/sh\necho 'generator failed' >&2\nexit 23\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(bin, "terraform")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nif [ \"$1\" = providers ]; then printf '{}\\n'; fi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	root := repoRoot(t)
	relativeCLI, err := filepath.Rel(root, cli)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("make", "-j1", "docs-check", "TFPLUGINDOCS="+generator, "TF_BIN="+relativeCLI)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("docs-check succeeded after the generator failed:\n%s", out)
	}
	if !strings.Contains(string(out), "generator failed") {
		t.Fatalf("docs-check did not reach the failing generator: %v\n%s", err, out)
	}
}

func TestDocsGenerationUsesSelectedSchema(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`TF_BIN="$(TF_BIN)" TF_REGISTRY_HOST="$(TF_REGISTRY_HOST)"`,
		`PROVIDER_NAME="$(PROVIDER_NAME)" ./scripts/generate-provider-docs.sh "$(TFPLUGINDOCS)"`,
	} {
		if !strings.Contains(string(makefile), want) {
			t.Errorf("docs recipe does not pass its schema inputs: missing %q", want)
		}
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts/generate-provider-docs.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`plugin_dir="$tmp/plugins/$registry_host/`,
		`"$tf_path" providers schema -json`,
		`--providers-schema "$tmp/rendered-providers-schema.json"`,
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("schema generation wrapper is missing %q", want)
		}
	}
}

func TestRealUpgradeUsesRealAcceptanceTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		target  string
		timeout string
		args    []string
	}{
		{name: "real default", target: "upgrade-test-real", timeout: "6h"},
		{name: "real override", target: "upgrade-test-real", timeout: "9h", args: []string{"TESTACC_REAL_TIMEOUT=9h"}},
		{name: "fake", target: "upgrade-test", timeout: "20m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-n", "--no-print-directory", tc.target, "UPGRADE_CLIS=terraform", "UPGRADE_KEEP=1"}, tc.args...)
			cmd := exec.Command("make", args...)
			cmd.Dir = repoRoot(t)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("make %s: %v\n%s", tc.target, err, out)
			}
			if !strings.Contains(string(out), "-timeout "+tc.timeout+" ") {
				t.Errorf("%s did not use timeout %s:\n%s", tc.target, tc.timeout, out)
			}
		})
	}
}
