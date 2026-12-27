package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const repo = "../../.."

// stubLint is a directory holding a golangci-lint that prints version, as
// each release prints it.
func stubLint(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = version ]; then\n  printf '%%s\\n' '%s'\n  exit 0\nfi\necho \"unexpected: $*\" >&2\nexit 1\n", version)
	if err := os.WriteFile(filepath.Join(dir, "golangci-lint"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// doctorWith runs the doctor with dirs ahead of this PATH, so go, make and
// terraform stay visible and only what the case stubs changes.
func doctorWith(t *testing.T, osName string, extra []string, path string, dirs ...string) (string, int) {
	t.Helper()
	env := append([]string{}, extra...)
	env = append(env, "PATH="+strings.Join(append(dirs, path), string(os.PathListSeparator)), "HOME="+os.Getenv("HOME"))
	var out bytes.Buffer
	code := run(env, osName, repo, &out)
	return out.String(), code
}

// Doctor must not green-light golangci-lint v1, or a v2 built with a Go
// older than go.mod.
func TestDoctorRefusesAnOldLinter(t *testing.T) {
	// Set up each executable before calling doctor in this serial test.
	path := os.Getenv("PATH")
	for _, c := range []struct {
		name, version string
		want          []string
		ready         bool
	}{
		{"v1", "golangci-lint has version 1.64.8 built with go1.23.6 from abc on 2024-01-01",
			[]string{"golangci-lint 1.64.8 is too old; need v2", "make lint-install", "Tier 1 cannot run"}, false},
		{"v2 built with Go 1.25", "golangci-lint has version 2.5.0 built with go1.25.0 from abc on 2025-01-01",
			[]string{"golangci-lint 2.5.0 was built with go1.25.0"}, false},
		// go.mod declares a patch release, so the floor compares the patch
		// too: 1.26.11 sorts below 1.26.12, which a major.minor compare would
		// have let through.
		{"an older patch of the go.mod minor", "golangci-lint has version 2.13.2 built with go1.26.11 from abc on 2025-01-01",
			[]string{"was built with go1.26.11; need go1.26.12+"}, false},
		{"v2 built with the go.mod Go", "golangci-lint has version 2.13.2 built with go1.26.12 from abc on 2025-01-01",
			[]string{"ok   golangci-lint 2.13.2 (built with go1.26.12)"}, true},
		{"a version that doesn't parse", "something else", []string{"its version could not be parsed", "output was: something else"}, false},
		{"no Go version in the output", "golangci-lint has version 2.13.2", []string{"could not read the Go version golangci-lint was built with"}, true},
	} {
		out, code := doctorWith(t, "darwin", nil, path, stubLint(t, c.version))
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: the doctor didn't say %q\n%s", c.name, want, out)
			}
		}
		if lintMissed := regexp.MustCompile(`MISS +golangci-lint`).MatchString(out); lintMissed == c.ready {
			t.Errorf("%s: golangci-lint marked MISS %v, want %v\n%s", c.name, lintMissed, !c.ready, out)
		}
		if !c.ready && (code == 0 || strings.Contains(out, "Tier 1 is ready")) {
			t.Errorf("%s: tier 1 passed with this linter: exit %d", c.name, code)
		}
	}

	// make lint-install builds the linter with go.mod's Go.
	makefile, err := os.ReadFile(filepath.Join(repo, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(makefile), "GOTOOLCHAIN=$(GOLANGCI_LINT_GOTOOLCHAIN)") || !strings.Contains(string(makefile), "MODULE_GO_VERSION") {
		t.Error("lint-install does not build the linter with the module's Go version")
	}
}

// The dev override check reads every shape Terraform accepts: one line,
// several lines, a full registry address, an empty file, a directory with no
// binary in it, and a file that isn't there.
func TestDoctorReadsTheDevOverride(t *testing.T) {
	ok := stubLint(t, "golangci-lint has version 2.13.2 built with go1.26.12 from abc on 2025-01-01")
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "terraform-provider-k0rdent"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "terraform-provider-path"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	looksLikeBin := filepath.Join(dir, "contains-directory")
	if err := os.MkdirAll(filepath.Join(looksLikeBin, "terraform-provider-k0rdent"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, body, want string }{
		{"one line", `provider_installation { dev_overrides { "k0rdent/k0rdent" = "` + bin + `" } direct {} }`, "dev override resolves"},
		{"several lines", "provider_installation {\n  dev_overrides {\n    \"k0rdent/k0rdent\" = \"" + bin + "\"\n  }\n  direct {}\n}", "dev override resolves"},
		{"a registry host", "provider_installation {\n  dev_overrides {\n    \"registry.terraform.io/k0rdent/k0rdent\" = \"" + bin + "\"\n  }\n}", "dev override resolves"},
		{"directory in place of binary", `provider_installation { dev_overrides { "k0rdent/k0rdent" = "` + looksLikeBin + `" } }`, "names a directory with no provider binary"},
		{"empty", "", "has no dev override in it"},
		{"commented mapping", "provider_installation {\n  dev_overrides {\n    # \"k0rdent/k0rdent\" = \"" + bin + "\"\n    // \"k0rdent/k0rdent\" = \"" + bin + "\"\n  }\n}", "has no dev override in it"},
		{"invalid HCL before mapping", ";\nprovider_installation {\n  dev_overrides {\n    \"k0rdent/k0rdent\" = \"" + bin + "\"\n  }\n}", "isn't valid HCL"},
		{"mirror after empty override", fmt.Sprintf("provider_installation {\n  dev_overrides {\n  } # no overrides\n  filesystem_mirror { \"path\" = %q }\n}", bin), "has no dev override in it"},
		{"no binary", "provider_installation {\n  dev_overrides {\n    \"k0rdent/k0rdent\" = \"" + filepath.Join(dir, "nowhere") + "\"\n  }\n}", "names a directory with no provider binary"},
	} {
		checkDoctorDevOverride(t, dir, ok, c.name, c.body, c.want)
	}
	out, code := doctorWith(t, "darwin", []string{"TF_CLI_CONFIG_FILE=" + filepath.Join(dir, "absent.rc")}, os.Getenv("PATH"), ok)
	if !strings.Contains(out, "points at a file that is not there") || code == 0 {
		t.Errorf("a missing TF_CLI_CONFIG_FILE was not reported, or didn't fail tier 1\n%s", out)
	}
}

func checkDoctorDevOverride(t *testing.T, dir, linter, name, body, want string) {
	t.Helper()
	rc := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".rc")
	if err := os.WriteFile(rc, []byte(body+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := doctorWith(t, "darwin", []string{"TF_CLI_CONFIG_FILE=" + rc}, os.Getenv("PATH"), linter)
	if !strings.Contains(out, want) {
		t.Errorf("override case %s did not report %q\n%s", name, want, out)
	}
	if name == "empty" && (!strings.Contains(out, "normal registry") ||
		!strings.Contains(out, "local development build") || strings.Contains(out, "never published")) {
		t.Errorf("empty override advice is wrong\n%s", out)
	}
	if name == "invalid HCL before mapping" && (code == 0 ||
		!strings.Contains(out, rc+":1,1") || !strings.Contains(out, "Invalid character") ||
		!strings.Contains(out, "Fix the syntax") || strings.Contains(out, "dev override resolves")) {
		t.Errorf("invalid override diagnostic or exit code %d is wrong\n%s", code, out)
	}
}

// Install hints on Linux must not be Homebrew-only. The hint is only printed
// for a tool that is missing, and a GitHub runner has kind installed, so on CI
// a check that waited for a real kind miss asserted nothing. Instead, on any
// host, the doctor is told it's on Linux and kind is hidden from PATH.
func TestDoctorGivesLinuxHints(t *testing.T) {
	mirrors := t.TempDir()
	var path []string
	for i, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(dir, "kind")); err == nil {
			dir = mirrorPathWithoutKind(t, dir, filepath.Join(mirrors, fmt.Sprint(i)))
		}
		path = append(path, dir)
	}
	ok := stubLint(t, "golangci-lint has version 2.13.2 built with go1.26.12 from abc on 2025-01-01")
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	out, _ := doctorWith(t, "linux", nil, strings.Join(path, string(os.PathListSeparator)), ok)
	if !strings.Contains(out, "kind is not on PATH") {
		t.Fatalf("kind was hidden from PATH and the doctor did not report it\n%s", out)
	}
	if !strings.Contains(out, "kind.sigs.k8s.io") {
		t.Errorf("the Linux kind miss did not give a non-brew hint\n%s", out)
	}
	if strings.Contains(out, "brew install") {
		t.Errorf("the Linux doctor printed a Homebrew hint\n%s", out)
	}
}

func TestDoctorSucceedsOnAReadyHost(t *testing.T) {
	dir := t.TempDir()
	scripts := map[string]string{
		"make":      "#!/bin/sh\nprintf 'GNU Make 4.4\\n'\n",
		"go":        "#!/bin/sh\nif [ \"$1\" = env ] && [ \"$2\" = GOVERSION ]; then\n  printf 'go1.26.12\\n'\n  exit 0\nfi\nexit 1\n",
		"terraform": "#!/bin/sh\nprintf 'Terraform v1.15.5\\n'\n",
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lint := stubLint(t, "golangci-lint has version 2.13.2 built with go1.26.12 from abc on 2025-01-01")
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	out, code := doctorWith(t, "darwin", nil, t.TempDir(), dir, lint)
	if code != 0 || !strings.Contains(out, "Tier 1 is ready") {
		t.Fatalf("a fully provisioned tier 1 exited %d:\n%s", code, out)
	}
	if strings.Contains(out, "python3") {
		t.Errorf("the ready-host check still requires Python:\n%s", out)
	}
}

func TestDoctorSkipsRelativePathEntries(t *testing.T) {
	current, diagnostic, process := t.TempDir(), t.TempDir(), t.TempDir()
	for dir, version := range map[string]string{current: "v0.0.1", diagnostic: "v1.2.3", process: "v9.9.9"} {
		script := "#!/bin/sh\nprintf 'Terraform " + version + "\\n'\n"
		if err := os.WriteFile(filepath.Join(dir, "terraform"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(current)
	t.Setenv("PATH", process)

	path := strings.Join([]string{".", "", diagnostic}, string(os.PathListSeparator))
	var out bytes.Buffer
	run([]string{"PATH=" + path}, "darwin", current, &out)
	if !strings.Contains(out.String(), "ok   terraform v1.2.3\n") {
		t.Fatalf("doctor did not run Terraform from the absolute diagnostic PATH entry:\n%s", &out)
	}
}

func TestSetupGuideMatchesDoctorPrerequisites(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(repo, "TESTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(raw), "\n## Set up\n")
	setup, _, endFound := strings.Cut(rest, "\n## ")
	if !found || !endFound {
		t.Fatal("could not find the setup section")
	}
	for _, outdated := range []string{"Python 3", "brew install make go python", "checks every local prerequisite"} {
		if strings.Contains(setup, outdated) {
			t.Errorf("setup still says %q", outdated)
		}
	}
}

// A tool missing from tier 1 fails it, with an install hint, and the result
// says how many are missing.
func TestDoctorFailsTierOneOnAMissingTool(t *testing.T) {
	t.Parallel()
	out, code := doctorWith(t, "darwin", nil, t.TempDir())
	for _, want := range []string{"make is not on PATH", "go is not on PATH", "neither terraform nor tofu is on PATH",
		"golangci-lint is not on PATH", "install: brew install go", "Tier 1 cannot run"} {
		if !strings.Contains(out, want) {
			t.Errorf("an empty PATH: the doctor didn't say %q\n%s", want, out)
		}
	}
	if code != 1 {
		t.Errorf("an empty PATH exited %d, want 1", code)
	}
}

func TestDoctorNamesRealAPIStackForLowCPU(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\n  version) printf '27.0\\n' ;;\n  info) printf '4\\n' ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	out, _ := doctorWith(t, "darwin", nil, t.TempDir(), dir)
	if !strings.Contains(out, "make real-api-stack") || strings.Contains(out, "kind-up") {
		t.Fatalf("low-CPU advice names the wrong target:\n%s", out)
	}
}

func TestDoctorMakefileHintsWhenGoIsTooOld(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = env ]; then
  case "$2" in
    GOOS) printf 'darwin\n' ;;
    GOARCH) printf 'arm64\n' ;;
  esac
  exit 0
fi
if { [ "$1" = list ] && [ "$2" = -m ]; } || [ "$1" = run ]; then
  printf '%s\n' 'go: go.mod requires go >= 1.27.5 (running go 1.27.4; GOTOOLCHAIN=local)' >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	cmd := exec.Command("make", "--no-print-directory", "-C", repo, "doctor")
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "GOTOOLCHAIN=local")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("make doctor succeeded with an old Go:\n%s", out)
	}
	if !strings.Contains(string(out), "Install Go 1.26.12 or newer: https://go.dev/doc/install") {
		t.Fatalf("make doctor didn't print the Go installation hint:\n%s", out)
	}
}

func mirrorPathWithoutKind(t *testing.T, dir, mirror string) string {
	t.Helper()
	if err := os.MkdirAll(mirror, 0o750); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "kind" {
			continue
		}
		if err := os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(mirror, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	return mirror
}
