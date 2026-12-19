package repocheck

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const releaseFixtureVersion = "0.1.4"
const releaseFixtureManifest = "{\"version\":1}\n"

var releaseFixturePlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64", "windows_amd64"}

func TestReleaseDispatchChecksOldTagBinaries(t *testing.T) {
	root := repoRoot(t)
	release := filepath.Join(t.TempDir(), "release")
	expectReleaseTool(t, []int{0}, root, "go", "build", "-o", release, "./internal/tools/release")
	jobs := releaseDispatchJobs(t)

	workspace := t.TempDir()
	writeReleaseFixture(t, workspace, "Makefile", readReleaseFixture(t, root, "Makefile"), 0o600)
	if err := os.CopyFS(filepath.Join(workspace, "scripts"), os.DirFS(filepath.Join(root, "scripts"))); err != nil {
		t.Fatal(err)
	}

	runner := releaseFixtureRunner(t)
	tagSource := t.TempDir()
	writeReleaseFixture(t, tagSource, "README.md", "Old readme\n", 0o600)
	writeReleaseFixture(t, tagSource, ".go-release-version", "1.27.3\n", 0o600)
	writeReleaseFixture(t, tagSource, ".goreleaser.yaml", "version: 2\n", 0o600)
	writeReleaseFixture(t, tagSource, ".gitignore", "dist/\n", 0o600)
	writeReleaseFixture(t, tagSource, "Makefile", "all:\n\t@echo historical tag\n", 0o600)
	writeReleaseFixture(t, tagSource, "scripts/run-goreleaser.sh", `#!/bin/sh
set -eu
exec go run "github.com/goreleaser/goreleaser/v2@$GORELEASER_VERSION" "$@"
`, 0o700)
	writeReleaseFixture(t, tagSource, "scripts/place-manifest.sh", "#!/bin/sh\nset -eu\ntest -d \"$1\"\n", 0o700)
	gitInScratch(t, tagSource, "init", "-q")
	gitInScratch(t, tagSource, "add", ".")
	commitReleaseFixture(t, tagSource, "Old tag")
	gitInScratch(t, workspace, "init", "-q")
	writeReleaseFixture(t, workspace, "README.md", "Current readme\n", 0o600)
	gitInScratch(t, workspace, "add", "README.md")
	commitReleaseFixture(t, workspace, "Workflow checkout")
	gitInScratch(t, workspace, "fetch", "-q", tagSource, "HEAD")
	t.Setenv("TAG_COMMIT", strings.TrimSpace(gitInScratch(t, workspace, "rev-parse", "FETCH_HEAD")))

	fixtures := t.TempDir()
	writeUnsignedReleaseFixture(t, fixtures)
	bin := t.TempDir()
	writeReleaseFixture(t, bin, "go", `#!/bin/sh
set -eu
case "$1 $2" in
  "env GOVERSION") test "$GOTOOLCHAIN" = local; echo "${FIXTURE_GO_VERSION-go1.27.3}" ;;
  "env GOOS") echo linux ;;
  "env GOARCH") echo amd64 ;;
  "run ./internal/tools/release") shift 2; exec "$FIXTURE_RELEASE" "$@" ;;
  "build -o") cp "$FIXTURE_RELEASE" "$3" ;;
  "run github.com/goreleaser/goreleaser/v2@"*)
    # Resolve the working directory before checking it so a logical PWD cannot hide an alias.
    cd -P .
    test "$(pwd -P)" = "$(cd "$RUNNER_TEMP/tagged" && pwd -P)"
    test "$GORELEASER_CURRENT_TAG" = v0.1.4
    case "$3 $4 ${5-}" in
      "build --clean ") ;;
      "release --clean --skip=sign,publish,announce") ;;
      *) exit 70 ;;
    esac
    for platform in darwin_amd64 darwin_arm64 linux_amd64 linux_arm64 windows_amd64; do
      suffix=
      if [ "$platform" = windows_amd64 ]; then suffix=.exe; fi
      mkdir -p "dist/provider_${platform}_v1"
      printf '%s\n' "$platform" > "dist/provider_${platform}_v1/terraform-provider-k0rdent_v0.1.4$suffix"
    done
    if [ "$3" = release ]; then cp "$RELEASE_FIXTURES/"* dist/; fi
    ;;
  "run golang.org/x/vuln/cmd/govulncheck@"*)
    for last do :; done
    cat "$last" >> "$RUNNER_TEMP/scanned"
    ;;
  *) exit 71 ;;
esac
`, 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FIXTURE_RELEASE", release)
	t.Setenv("RELEASE_FIXTURES", fixtures)
	t.Setenv("RELEASE_TAG", "v"+releaseFixtureVersion)
	t.Setenv("GORELEASER_CURRENT_TAG", "v"+releaseFixtureVersion)
	t.Setenv("GORELEASER_VERSION", "v2.18.2")
	t.Setenv("RUNNER_TEMP", runner)
	t.Setenv("GITHUB_OUTPUT", filepath.Join(runner, "output"))
	t.Setenv("REGISTRY_MANIFEST_SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(releaseFixtureManifest))))

	expectReleaseTool(t, []int{0}, tagSource, "bash", "-c", releaseDispatchStep(t, jobs, "build-release-artifacts", "require-tagged-config"))
	t.Run("different Go toolchain", func(t *testing.T) {
		t.Setenv("RUNNER_TEMP", releaseFixtureRunner(t))
		t.Setenv("FIXTURE_GO_VERSION", "go1.27.2")
		expectReleaseFailure(t, tagSource, releaseDispatchStep(t, jobs, "build-release-artifacts", "build"), "Go toolchain mismatch")
	})
	expectReleaseTool(t, []int{0}, tagSource, "bash", "-c", releaseDispatchStep(t, jobs, "build-release-artifacts", "build"))
	verify := releaseDispatchStep(t, jobs, "verify-release-artifacts", "verify")
	t.Run("old tag", func(t *testing.T) {
		expectReleaseTool(t, []int{0}, workspace, "bash", "-c", verify)
		scanned := strings.Fields(readReleaseFixture(t, runner, "scanned"))
		slices.Sort(scanned)
		if !slices.Equal(scanned, releaseFixturePlatforms) {
			t.Fatalf("scanned %v, want all five release binaries", scanned)
		}
		output := strings.TrimSpace(readReleaseFixture(t, runner, "output"))
		digest, ok := strings.CutPrefix(output, "payload_sha256=")
		if !ok || len(digest) != 64 {
			t.Fatalf("invalid verified payload output %q", output)
		}
		t.Setenv("EXPECTED_SHA256", digest)
		sign := releaseDispatchStep(t, jobs, "build-signed-artifacts", "verify-payload")
		expectReleaseTool(t, []int{0}, workspace, "bash", "-c", sign)
		writeReleaseFixture(t, runner, "approved/dist/"+releaseFixtureName("linux_amd64"), "changed\n", 0o600)
		expectReleaseFailure(t, workspace, sign, "Verified release payload changed")
	})
	t.Run("build digest mismatch", func(t *testing.T) {
		dist := filepath.Join(runner, "handoff/release")
		name := releaseFixtureName("linux_amd64")
		original := readReleaseFixture(t, dist, name)
		t.Cleanup(func() { writeReleaseFixture(t, dist, name, original, 0o600) })
		writeReleaseFixture(t, dist, name, "changed\n", 0o600)
		expectReleaseFailure(t, workspace, verify, "differ")
	})
	t.Run("archive binary differs from scanned bytes", func(t *testing.T) {
		handoff := filepath.Join(runner, "handoff")
		name := "release/" + releaseFixtureName("linux_amd64")
		original := readReleaseFixture(t, handoff, name)
		buildHashes := readReleaseFixture(t, handoff, "build.sha256")
		t.Cleanup(func() {
			writeReleaseFixture(t, handoff, name, original, 0o600)
			writeReleaseFixture(t, handoff, "build.sha256", buildHashes, 0o600)
		})
		writeReleaseFixture(t, handoff, name, releaseFixtureZip(t, "linux_amd64", "changed\n"), 0o600)
		expectReleaseTool(t, []int{0}, handoff, "bash", "-e", "-o", "pipefail", "-c", "find scan release -type f -exec sha256sum {} + | LC_ALL=C sort > build.sha256")
		expectReleaseFailure(t, workspace, verify, "differs from the scanned binary")
	})
	t.Run("missing trusted checker", func(t *testing.T) {
		if err := os.Remove(filepath.Join(workspace, "scripts/check-release-binaries.sh")); err != nil {
			t.Fatal(err)
		}
		expectReleaseFailure(t, workspace, verify, "Missing trusted release checker")
	})
}

func TestReleaseDispatchRejectsMissingPrerequisites(t *testing.T) {
	jobs := releaseDispatchJobs(t)
	check := releaseDispatchStep(t, jobs, "build-release-artifacts", "require-tagged-config")
	dir := t.TempDir()
	expectReleaseFailure(t, dir, check, "Backport .go-release-version")
	writeReleaseFixture(t, dir, ".go-release-version", "1.27\n", 0o600)
	expectReleaseFailure(t, dir, check, "Backport .go-release-version")
	writeReleaseFixture(t, dir, ".go-release-version", "1.27.3\n", 0o600)
	expectReleaseFailure(t, dir, check, "Backport .goreleaser.yaml")

	gitInScratch(t, dir, "init", "-q")
	commitReleaseFixture(t, dir, "Tag without toolchain")
	t.Setenv("RUNNER_TEMP", t.TempDir())
	t.Setenv("TAG_COMMIT", "HEAD")
	expectReleaseFailure(t, dir, releaseDispatchStep(t, jobs, "validate-release-tag", "tagged-proof"), "Backport .go-release-version")
	expectReleaseFailure(t, dir, releaseDispatchStep(t, jobs, "build-signed-artifacts", "validate-signed"), "Missing trusted release checker")
}

func commitReleaseFixture(t *testing.T, dir, message string) {
	t.Helper()
	gitInScratch(t, dir, "-c", "user.name=Release fixture", "-c", "user.email=release@example.test", "commit", "--allow-empty", "-qm", message)
}

func releaseFixtureRunner(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		data, err := exec.Command("getconf", "DARWIN_USER_TEMP_DIR").Output()
		if err != nil {
			t.Fatal(err)
		}
		dir, err := os.MkdirTemp(strings.TrimSpace(string(data)), "release-old-tag-") //nolint:usetesting // exercise the native macOS path aliases
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(dir); err != nil {
				t.Error(err)
			}
		})
		return dir
	}
	runner := filepath.Join(t.TempDir(), "runner")
	if err := os.Symlink(t.TempDir(), runner); err != nil {
		t.Fatal(err)
	}
	return runner
}

func releaseDispatchStep(t *testing.T, jobs map[string]releaseDispatchJob, job, id string) string {
	t.Helper()
	for _, step := range jobs[job].Steps {
		if step.ID == id {
			return step.Run
		}
	}
	t.Fatalf("missing %s step in %s", id, job)
	return ""
}

func expectReleaseFailure(t *testing.T, dir, script, message string) {
	t.Helper()
	out := expectReleaseTool(t, []int{1}, dir, "bash", "-c", script)
	if !strings.Contains(out, message) {
		t.Fatalf("expected %q, got %s", message, out)
	}
}

func releaseFixtureName(platform string) string {
	return "terraform-provider-k0rdent_" + releaseFixtureVersion + "_" + platform + ".zip"
}

func releaseFixtureZip(t *testing.T, platform, content string) string {
	t.Helper()
	var out bytes.Buffer
	zipper := zip.NewWriter(&out)
	name := "terraform-provider-k0rdent_v" + releaseFixtureVersion
	if platform == "windows_amd64" {
		name += ".exe"
	}
	file, err := zipper.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	readme, err := zipper.Create("README.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readme.Write([]byte("Old readme\n")); err != nil {
		t.Fatal(err)
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func writeUnsignedReleaseFixture(t *testing.T, dir string) {
	t.Helper()
	prefix := "terraform-provider-k0rdent_" + releaseFixtureVersion
	files := map[string]string{prefix + "_manifest.json": releaseFixtureManifest}
	for _, platform := range releaseFixturePlatforms {
		name := releaseFixtureName(platform)
		files[name] = releaseFixtureZip(t, platform, platform+"\n")
		files[name+".sbom.json"] = "{}\n"
	}
	var sums strings.Builder
	for name, content := range files {
		writeReleaseFixture(t, dir, name, content, 0o600)
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256([]byte(content)), name)
	}
	writeReleaseFixture(t, dir, prefix+"_SHA256SUMS", sums.String(), 0o600)
}
