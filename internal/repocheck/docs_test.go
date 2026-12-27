package repocheck

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func docsStubs(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "commands.log")
	scripts := map[string]string{
		"go": `#!/bin/sh
if [ "$1" = env ] && [ "$2" = GOOS ]; then echo linux; exit 0; fi
if [ "$1" = env ] && [ "$2" = GOARCH ]; then echo amd64; exit 0; fi
if [ "$1" = run ] && [ "$2" = ./internal/tools/changelog ]; then exec cat CHANGELOG.md; fi
if [ "$1" = run ]; then exit 0; fi
if [ "$1" = build ]; then
  while [ "$#" -gt 0 ]; do
    if [ "$1" = -o ]; then shift; : > "$1"; chmod +x "$1"; exit 0; fi
    shift
  done
fi
exit 2
`,
		"tofu": `#!/bin/sh
printf 'tofu' >> "$DOCS_LOG"
printf ' %s' "$@" >> "$DOCS_LOG"
printf '\n' >> "$DOCS_LOG"
if [ "$1" = init ] && ! grep -Fq "source = \"$TF_REGISTRY_HOST/hashicorp/k0rdent\"" provider.tf; then
  echo 'provider source does not match the filesystem mirror' >&2
  exit 24
fi
if [ "$1" = providers ]; then
  printf '%s\n' '{"provider_schemas":{"registry.opentofu.org/hashicorp/k0rdent":{"provider":{}}}}'
fi
`,
		"tfplugindocs": `#!/bin/sh
printf 'tfplugindocs' >> "$DOCS_LOG"
printf ' %s' "$@" >> "$DOCS_LOG"
printf '\n' >> "$DOCS_LOG"
if [ "$DOCS_GENERATOR_FAIL" = 1 ]; then echo 'generator failed' >&2; exit 23; fi
while [ "$#" -gt 0 ]; do
  if [ "$1" = --providers-schema ]; then shift; cat "$1" >> "$DOCS_LOG"; exit 0; fi
  shift
done
echo 'no providers schema argument' >&2
exit 2
`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return bin, log
}

func runDocsMake(t *testing.T, target, bin, log, tfBin string, failGenerator bool) (int, string) {
	t.Helper()
	root := repoRoot(t)
	cmd := exec.Command("make", "--no-print-directory", target)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PATH="+bin+":/usr/bin:/bin",
		"TF_BIN="+tfBin,
		"TF_REGISTRY_HOST=registry.opentofu.org",
		"TFPLUGINDOCS="+filepath.Join(bin, "tfplugindocs"),
		"DOCS_LOG="+log,
		"DOCS_GENERATOR_FAIL=0",
	)
	if failGenerator {
		cmd.Env = append(cmd.Env[:len(cmd.Env)-1], "DOCS_GENERATOR_FAIL=1")
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), string(out)
	}
	t.Fatalf("could not start make %s: %v", target, err)
	return 0, ""
}

func TestDocsGenerationUsesConfiguredCLI(t *testing.T) {
	bin, log := docsStubs(t)
	code, out := runDocsMake(t, "docs", bin, log, "tofu", false)
	if code != 0 {
		t.Fatalf("make docs exited %d with an OpenTofu-only PATH\n%s", code, out)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	commands := string(raw)
	for _, want := range []string{"tofu init", "tofu providers schema -json", "--providers-schema", "registry.terraform.io/hashicorp/k0rdent"} {
		if !strings.Contains(commands, want) {
			t.Errorf("docs command log doesn't contain %q\n%s", want, commands)
		}
	}
	if strings.Contains(commands, "registry.opentofu.org/hashicorp/") {
		t.Errorf("the generated schema kept the OpenTofu registry address\n%s", commands)
	}
}

func TestDocsGenerationResolvesRelativeCLI(t *testing.T) {
	bin, log := docsStubs(t)
	tfBin, err := filepath.Rel(repoRoot(t), filepath.Join(bin, "tofu"))
	if err != nil {
		t.Fatal(err)
	}
	code, out := runDocsMake(t, "docs", bin, log, tfBin, false)
	if code != 0 {
		t.Fatalf("make docs exited %d with a relative CLI path\n%s", code, out)
	}
}

func TestDocsCheckPropagatesGenerationFailure(t *testing.T) {
	bin, log := docsStubs(t)
	code, out := runDocsMake(t, "docs-check", bin, log, "tofu", true)
	if code == 0 || !strings.Contains(out, "generator failed") {
		t.Fatalf("make docs-check exited %d after generator failure\n%s", code, out)
	}
}
