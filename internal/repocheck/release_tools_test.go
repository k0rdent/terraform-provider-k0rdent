package repocheck

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func startReleaseToolTest(t *testing.T) string {
	t.Helper()
	if os.Getenv("REPOCHECK_RELEASE_TOOLS") != "1" {
		t.Skip("run via the named release test target in Makefile")
	}
	root := repoRoot(t)
	if os.Getenv("TOOLS_BIN") == "" {
		t.Setenv("TOOLS_BIN", filepath.Join(root, ".tools", "bin"))
	}
	return root
}

func runReleaseTool(t *testing.T, dir, tool string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), tool, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		return exited.ExitCode(), string(out)
	}
	t.Fatalf("could not start %s: %v", tool, err)
	return 0, ""
}

func expectReleaseTool(t *testing.T, exits []int, dir, tool string, args ...string) string {
	t.Helper()
	code, output := runReleaseTool(t, dir, tool, args...)
	if !slices.Contains(exits, code) {
		t.Fatalf("%s %v exited %d, want %v\n%s", tool, args, code, exits, output)
	}
	return output
}

func writeReleaseFixture(t *testing.T, dir, name, content string, mode os.FileMode) {
	t.Helper()
	target := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func readReleaseFixture(t *testing.T, dir, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func initReleaseFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitInScratch(t, dir, "init", "-q")
	return dir
}

func replaceReleaseFixture(t *testing.T, dir, name, pattern, replacement string) {
	t.Helper()
	content := readReleaseFixture(t, dir, name)
	at := regexp.MustCompile(pattern).FindStringIndex(content)
	if at == nil {
		t.Fatalf("fixture %s has no match for %q", name, pattern)
	}
	writeReleaseFixture(t, dir, name, content[:at[0]]+replacement+content[at[1]:], 0o600)
}

func buildRepoAuditFixture(t *testing.T, root string) string {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "repoaudit")
	expectReleaseTool(t, []int{0}, root, "go", "build", "-o", gate, "./internal/tools/repoaudit")
	return gate
}

func TestReleaseWorkflowAudit(t *testing.T) {
	root := startReleaseToolTest(t)
	gate := buildRepoAuditFixture(t, root)
	if os.Getenv("CARGO_TARGET_DIR") == "" {
		t.Setenv("CARGO_TARGET_DIR", t.TempDir())
	}
	for _, variable := range []string{"GH_TOKEN", "GITHUB_TOKEN", "ZIZMOR_GITHUB_TOKEN"} {
		t.Setenv(variable, "")
		if err := os.Unsetenv(variable); err != nil {
			t.Fatal(err)
		}
	}
	const ci = ".github/workflows/ci.yml"
	const nightly = ".github/workflows/nightly.yml"
	const pin = `uses: actions/setup-go@[0-9a-f]{40}[ \t]+# v[0-9.]+`
	tests := []struct {
		name, file, pattern, replacement, message string
		exits                                     []int
	}{
		{name: "repository", exits: []int{0}},
		{name: "expression in shell", file: ci, pattern: "run: make actionlint",
			replacement: `run: echo "` + "$" + `{{ github.event.pull_request.title }}"`, exits: []int{11, 12, 13, 14}},
		{name: "tag pin", file: ci, pattern: pin, replacement: "uses: actions/setup-go@v5", exits: []int{11, 12, 13, 14}},
		{name: "kept checkout token", file: nightly, pattern: `(?m)^[ \t]+with:\n[ \t]+persist-credentials: false\n`, exits: []int{11, 12, 13, 14}},
		{name: "unparseable workflow", file: ci, pattern: "- " + pin,
			replacement: "- { uses: actions/setup-go@v5 }", exits: []int{1}, message: "invalid YAML"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := initReleaseFixture(t)
			if err := os.CopyFS(filepath.Join(dir, ".github"), os.DirFS(filepath.Join(root, ".github"))); err != nil {
				t.Fatal(err)
			}
			const lock = "ci/zizmor/Cargo.lock"
			const toolchain = "ci/zizmor/rust-toolchain.toml"
			writeReleaseFixture(t, dir, lock, readReleaseFixture(t, root, lock), 0o600)
			writeReleaseFixture(t, dir, toolchain, readReleaseFixture(t, root, toolchain), 0o600)
			if test.file != "" {
				replaceReleaseFixture(t, dir, test.file, test.pattern, test.replacement)
			}
			out := expectReleaseTool(t, test.exits, dir, gate, "workflows")
			if test.message != "" && !strings.Contains(out, test.message) {
				t.Fatalf("expected %q in output\n%s", test.message, out)
			}
		})
	}
	t.Run("invalid dependency lock", func(t *testing.T) {
		dir := initReleaseFixture(t)
		const toolchain = "ci/zizmor/rust-toolchain.toml"
		writeReleaseFixture(t, dir, toolchain, readReleaseFixture(t, root, toolchain), 0o600)
		writeReleaseFixture(t, dir, "ci/zizmor/Cargo.lock", "[invalid", 0o600)
		out := expectReleaseTool(t, []int{1}, dir, gate, "workflows")
		if !strings.Contains(out, "failed to parse lock file") {
			t.Fatalf("zizmor build should refuse the invalid dependency lock\n%s", out)
		}
	})
	t.Run("changed cached crate", func(t *testing.T) {
		refuseChangedReleaseArchive(t, initReleaseFixture(t), gate, "workflows", "zizmor-*.crate", 1, "want")
	})
}

func refuseChangedReleaseArchive(t *testing.T, dir, gate, mode, pattern string, code int, message string) {
	t.Helper()
	archives, err := filepath.Glob(filepath.Join(os.Getenv("TOOLS_BIN"), pattern))
	if err != nil || len(archives) == 0 {
		t.Fatalf("no matching cached archive for %s: %v", pattern, err)
	}
	cache := t.TempDir()
	for _, path := range archives {
		writeReleaseFixture(t, cache, filepath.Base(path), "#!/bin/sh\nexit 0\n", 0o700)
	}
	t.Setenv("TOOLS_BIN", cache)
	out := expectReleaseTool(t, []int{code}, dir, gate, mode)
	if !strings.Contains(out, message) {
		t.Fatalf("cached archive refusal should mention %q\n%s", message, out)
	}
}

func TestReleaseSecretScan(t *testing.T) {
	root := startReleaseToolTest(t)
	t.Setenv("PUBLIC_TEXT_PRIVATE_WORDS", "zz-private-word-test")
	t.Setenv("TMPDIR", t.TempDir())
	dir := initReleaseFixture(t)
	gate := buildRepoAuditFixture(t, root)
	canBeClean := []int{0}
	expectFinding := []int{1}
	for _, name := range []string{".gitleaks.toml", ".go-release-version", "ci/gitleaks/go.mod", "ci/gitleaks/go.sum", ".github/public-text/denylist.txt", ".github/public-text/allowlist.txt", ".github/public-text/hashed.txt"} {
		writeReleaseFixture(t, dir, name, readReleaseFixture(t, root, name), 0o600)
	}
	writeReleaseFixture(t, dir, "clean.go", "package x\n", 0o600)
	gitInScratch(t, dir, "add", "-A")
	expectReleaseTool(t, canBeClean, dir, gate, "secrets")
	expectReleaseTool(t, canBeClean, dir, filepath.Join(root, "scripts", "hooks", "pre-commit"))

	// The fixed synthetic values are split so the test source can be scanned.
	hex := "b6cc8e3a" + "c7f89b1a" + "0ba8a772" + "e333b53d" + "c857f8b1" + "5d1df6c0" + "ab41b22a" + "4da72d39"
	token := "494ec599" + "b65d74d5" + "06e06de1" + "93b34ac5" + "ee6b"
	plant := func(content string) {
		t.Helper()
		writeReleaseFixture(t, dir, "planted.go", content, 0o600)
		gitInScratch(t, dir, "add", "planted.go")
	}

	tokenSource := fmt.Sprintf("token := %q\n", "ghp_"+token)
	plant(tokenSource)
	expectReleaseTool(t, expectFinding, dir, gate, "secrets")
	expectReleaseTool(t, expectFinding, dir, gate, "secrets", "--staged")
	plant(fmt.Sprintf("client_secret = %q\n", "k0r_fake_secret_"+hex))
	expectReleaseTool(t, canBeClean, dir, gate, "secrets")
	plant(fmt.Sprintf("client_secret = %q\n", "k0r_live_secret_"+hex))
	expectReleaseTool(t, expectFinding, dir, gate, "secrets")

	writeReleaseFixture(t, dir, "planted.go", "package x\n", 0o600)
	expectReleaseTool(t, expectFinding, dir, gate, "secrets", "--staged")
	gitInScratch(t, dir, "add", "planted.go")
	writeReleaseFixture(t, dir, "planted.go", tokenSource, 0o600)
	expectReleaseTool(t, canBeClean, dir, gate, "secrets", "--staged")

	gitInScratch(t, dir, "add", "planted.go")
	expectReleaseTool(t, expectFinding, dir, filepath.Join(root, "scripts", "hooks", "pre-commit"))
	expectReleaseTool(t, []int{2}, dir, gate, "secrets", "--bogus")
	const sums = "ci/gitleaks/go.sum"
	const sumPattern = `(?m)^(github\.com/zricethezav/gitleaks/v8 v\S+ h1:)[A-Za-z0-9+/=]+$`
	sumsText := readReleaseFixture(t, dir, sums)
	mismatched := regexp.MustCompile(sumPattern).ReplaceAllString(sumsText, "${1}"+strings.Repeat("A", 43)+"=")
	if mismatched == sumsText {
		t.Fatal("the gitleaks checksum control did not change the manifest")
	}
	writeReleaseFixture(t, dir, sums, mismatched, 0o600)
	out := expectReleaseTool(t, []int{2}, dir, gate, "secrets")
	if !strings.Contains(out, "checksum mismatch") {
		t.Fatalf("gitleaks build should refuse the planted checksum\n%s", out)
	}
}

func TestSecretsTargetSelectsStagedHygiene(t *testing.T) {
	out := expectReleaseTool(t, []int{0}, repoRoot(t), "make", "--no-print-directory", "-n", "secrets-test")
	recipe := regexp.MustCompile(`(?m)^REPOCHECK_RELEASE_TOOLS=1 go test .* -run '([^']+)'$`).FindStringSubmatch(out)
	if recipe == nil {
		t.Fatalf("secrets-test has no opted-in test selector:\n%s", out)
	}
	selector := regexp.MustCompile(recipe[1])
	for _, name := range []string{"TestReleaseSecretScan", "TestPreCommitChecksStagedHygiene"} {
		if !selector.MatchString(name) {
			t.Errorf("secrets-test selector %q excludes %s", selector, name)
		}
	}
}

func TestPreCommitChecksStagedHygiene(t *testing.T) {
	root := startReleaseToolTest(t)
	t.Setenv("PUBLIC_TEXT_PRIVATE_WORDS", "zz-private-word-test")
	dir := initReleaseFixture(t)
	for _, name := range []string{".gitleaks.toml", ".go-release-version", "ci/gitleaks/go.mod", "ci/gitleaks/go.sum", ".github/public-text/denylist.txt", ".github/public-text/allowlist.txt", ".github/public-text/hashed.txt"} {
		writeReleaseFixture(t, dir, name, readReleaseFixture(t, root, name), 0o600)
	}
	writeReleaseFixture(t, dir, "example.tfstate", "{}\n", 0o600)
	gitInScratch(t, dir, "add", "--", "example.tfstate")
	code, out := runReleaseTool(t, dir, filepath.Join(root, "scripts", "hooks", "pre-commit"))
	if code == 0 {
		t.Fatalf("the pre-commit hook accepted a staged state file\n%s", out)
	}
	if !strings.Contains(out, "example.tfstate has the restricted extension .tfstate") {
		t.Fatalf("the pre-commit hook should report the staged state file\n%s", out)
	}
}

func TestReleaseTools(t *testing.T) {
	root := startReleaseToolTest(t)
	dir := t.TempDir()
	tmp := t.TempDir()
	bin := filepath.Join(dir, "bin")
	writeReleaseFixture(t, dir, "bin/curl", `#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = -o ]; then printf 'not syft\n' > "$2"; shift; fi
  shift
done
`, 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", tmp)
	t.Setenv("RELEASE_TOOLS_WORK", dir)
	out := expectReleaseTool(t, []int{1}, root, filepath.Join(root, "scripts", "install-syft.sh"))
	if !regexp.MustCompile(`has checksum .*, want `).MatchString(out) {
		t.Fatalf("checksum refusal should identify the expected checksum\n%s", out)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed download left artifacts in %s: %v, %v", tmp, entries, err)
	}
	writeReleaseFixture(t, dir, "bin/go", `#!/bin/sh
[ "$1" = install ] || exit 0
touch "$RELEASE_TOOLS_WORK/go-ran"
cat > "$GOBIN/goreleaser" <<'TOOL'
#!/bin/sh
echo "$@" > "$RELEASE_TOOLS_WORK/fresh-ran"
TOOL
chmod +x "$GOBIN/goreleaser"
`, 0o700)
	writeReleaseFixture(t, dir, "bin/goreleaser", "#!/bin/sh\ntouch \"$RELEASE_TOOLS_WORK/stale-ran\"\n", 0o700)
	for _, target := range []string{"release-snapshot", "release"} {
		expectReleaseTool(t, []int{2}, root, "make", "-s", target)
		requireReleaseFixtureAbsent(t, dir, "go-ran")
		requireReleaseFixtureAbsent(t, dir, "stale-ran")
	}
	writeReleaseFixture(t, dir, "fake-syft-installer", `#!/bin/sh
mkdir -p "$RELEASE_TOOLS_WORK/tools" && echo "$RELEASE_TOOLS_WORK/tools"
`, 0o700)
	t.Setenv("SYFT_INSTALLER", filepath.Join(dir, "fake-syft-installer"))
	t.Setenv("GORELEASER_VERSION", "v0.0.0")
	expectReleaseTool(t, []int{0}, root, filepath.Join(root, "scripts", "run-goreleaser.sh"), "release", "--clean")
	if got := readReleaseFixture(t, dir, "fresh-ran"); got != "release --clean\n" {
		t.Fatalf("fresh goreleaser got %q, want release --clean", got)
	}
	requireReleaseFixtureAbsent(t, dir, "stale-ran")
	requireReleaseFixtureAbsent(t, dir, "tools")
}

func TestDoctorCompiledStatusesAndMakeFailure(t *testing.T) {
	root := repoRoot(t)
	doctor := filepath.Join(t.TempDir(), "doctor")
	expectReleaseTool(t, []int{0}, root, "go", "build", "-o", doctor, "./internal/tools/doctor")
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	code, out := runReleaseTool(t, root, doctor)
	if code != 1 || !strings.Contains(out, "prerequisite(s) missing") {
		t.Fatalf("compiled doctor with missing prerequisites exited %d:\n%s", code, out)
	}
	report, err := os.OpenFile(filepath.Join(t.TempDir(), "read-only-report"), os.O_CREATE|os.O_RDONLY, 0o400)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = report.Close() }()
	cmd := exec.Command(doctor)
	cmd.Dir = root
	cmd.Env = os.Environ()
	cmd.Stdout = report
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 2 || !strings.Contains(stderr.String(), "write the report") {
		t.Fatalf("compiled doctor with an unwritable report: %v, stderr %q", err, stderr.String())
	}
	code, out = runReleaseTool(t, root, makePath, "doctor")
	if code != 2 || !strings.Contains(out, "MISS go") {
		t.Fatalf("make doctor with no Go exited %d:\n%s", code, out)
	}
}

func TestAPIWalkthroughTargetUsesAPIOnlyMode(t *testing.T) {
	root := repoRoot(t)
	code, out := runReleaseTool(t, root, "make", "-n", "walkthrough-api-test")
	if code != 0 {
		t.Fatalf("dry run exited %d:\n%s", code, out)
	}
	for _, want := range []string{"WALKTHROUGH_API_ONLY=1", "TF_ACC=1", "AGAINST_FAKE=1", "go test ./internal/acceptance/ -tags=testmatrix"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run doesn't contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "testacc") {
		t.Errorf("API walkthrough still routes through general acceptance:\n%s", out)
	}
}

func TestUpgradeTargetAlwaysRunsAcceptance(t *testing.T) {
	root := repoRoot(t)
	code, out := runReleaseTool(t, root, "make", "-s", "test-fake-upgrade", "UPGRADE_CLIS=")
	if code == 0 || !strings.Contains(out, "UPGRADE_CLIS is empty") {
		t.Fatalf("empty UPGRADE_CLIS exited %d:\n%s", code, out)
	}
	code, out = runReleaseTool(t, root, "make", "-n", "test-fake-upgrade", "UPGRADE_CLIS=terraform", "TESTACC_HCL=1")
	if code != 0 {
		t.Fatalf("dry run exited %d:\n%s", code, out)
	}
	for _, want := range []string{"TESTACC_HCL=0", "go test ./internal/acceptance/ -tags=testmatrix", "TestAccPipeline_UpgradeFromPreviousRelease"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run doesn't contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "testacc-hcl") {
		t.Errorf("dry run still routes through testacc-hcl:\n%s", out)
	}
}

func requireReleaseFixtureAbsent(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("%s should be absent: %v", name, err)
	}
}
