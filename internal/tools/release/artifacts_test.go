package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const testManifest = `{"version": 1, "metadata": {"protocol_versions": ["6.0"]}}` + "\n"

// releaseDist lays out a release of version the way goreleaser does, with
// the registry manifest beside it in the directory's parent, and returns the
// directory.
func releaseDist(t *testing.T, version string) string {
	t.Helper()
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	if err := os.Mkdir(dist, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "terraform-registry-manifest.json"), []byte(testManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	var sums []string
	add := func(name string, body []byte) {
		if err := os.WriteFile(filepath.Join(dist, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		sums = append(sums, hex.EncodeToString(sum[:])+"  "+name)
	}
	for _, platform := range releasePlatforms {
		binary := providerName + "_v" + version
		if strings.HasPrefix(platform, "windows_") {
			binary += ".exe"
		}
		name := fmt.Sprintf("%s_%s_%s.zip", providerName, version, platform)
		add(name, zipOf(t, binary, "README.md"))
		add(name+".sbom.json", []byte("{}"))
	}
	add(providerName+"_"+version+"_manifest.json", []byte(testManifest))
	if err := os.WriteFile(filepath.Join(dist, providerName+"_"+version+"_SHA256SUMS"), []byte(strings.Join(sums, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dist
}

func zipOf(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, n := range names {
		f, err := w.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func validateArtifactsIn(t *testing.T, dist string, e env) error {
	t.Helper()
	var out bytes.Buffer
	return validateArtifacts(filepath.Dir(dist), dist, e, cliout.New(&out))
}

// rewriteSums recomputes the SHA256SUMS file from the files it lists, after a
// case changed one of them, so only the change under test is wrong.
func rewriteSums(t *testing.T, dist, version string, extra ...string) {
	t.Helper()
	path := filepath.Join(dist, providerName+"_"+version+"_SHA256SUMS")
	raw, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range append(strings.Split(strings.TrimSpace(string(raw)), "\n"), extra...) {
		name := strings.Fields(line)[len(strings.Fields(line))-1]
		body, err := os.ReadFile(filepath.Join(dist, name)) //nolint:gosec // the test's own file
		if err != nil {
			continue
		}
		sum := sha256.Sum256(body)
		lines = append(lines, hex.EncodeToString(sum[:])+"  "+name)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The artifacts check passes a release laid out as goreleaser lays it out,
// and refuses each way a release can be wrong before it reaches the
// registry. The signature cases need gpg and run in TestSigningKeyCheck.
func TestReleaseArtifacts(t *testing.T) {
	t.Parallel()
	unsigned := env{"REQUIRE_SIGNATURE": "false"}
	if err := validateArtifactsIn(t, releaseDist(t, "1.2.3"), unsigned); err != nil {
		t.Fatalf("a whole release was refused: %v", err)
	}
	if err := validateArtifactsIn(t, releaseDist(t, "1.2.3"), env{"REQUIRE_SIGNATURE": "false", "EXPECTED_VERSION": "1.2.3"}); err != nil {
		t.Fatalf("a release of the expected version was refused: %v", err)
	}
	zipName := func(platform string) string { return fmt.Sprintf("%s_1.2.3_%s.zip", providerName, platform) }
	for _, c := range []struct {
		name   string
		e      env
		breaks func(t *testing.T, dist string)
		want   string
	}{
		{"no release directory", unsigned, func(t *testing.T, dist string) { _ = os.RemoveAll(dist) }, "does not exist"},
		{"REQUIRE_SIGNATURE neither true nor false", env{"REQUIRE_SIGNATURE": "yes"}, nil, "REQUIRE_SIGNATURE must be true or false"},
		{"an archive missing", unsigned, func(t *testing.T, dist string) { _ = os.Remove(filepath.Join(dist, zipName("linux_arm64"))) }, "expected 5 provider archives, found 4"},
		{"an archive for a platform the release doesn't ship", unsigned, func(t *testing.T, dist string) {
			must(t, os.Rename(filepath.Join(dist, zipName("windows_amd64")), filepath.Join(dist, zipName("freebsd_amd64"))))
		}, "expected one archive for windows_amd64"},
		{"two versions in one release", unsigned, func(t *testing.T, dist string) {
			must(t, os.Rename(filepath.Join(dist, zipName("linux_arm64")), filepath.Join(dist, providerName+"_1.2.4_linux_arm64.zip")))
		}, "has version 1.2.4, expected 1.2.3"},
		{"an SBOM missing", unsigned, func(t *testing.T, dist string) {
			_ = os.Remove(filepath.Join(dist, zipName("darwin_arm64")+".sbom.json"))
		}, "missing " + zipName("darwin_arm64") + ".sbom.json"},
		{"an archive without its binary", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), zipOf(t, "README.md"), 0o600))
		}, "does not contain " + providerName + "_v1.2.3"},
		{"a windows binary without .exe", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("windows_amd64")), zipOf(t, providerName+"_v1.2.3"), 0o600))
		}, "does not contain " + providerName + "_v1.2.3.exe"},
		{"another version than expected", env{"REQUIRE_SIGNATURE": "false", "EXPECTED_VERSION": "1.2.4"}, nil, "archives have version 1.2.3, expected 1.2.4"},
		{"a manifest that isn't the committed one", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, providerName+"_1.2.3_manifest.json"), []byte("{}"), 0o600))
			rewriteSums(t, dist, "1.2.3")
		}, "differs from terraform-registry-manifest.json"},
		{"a second checksums file", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, providerName+"_1.2.2_SHA256SUMS"), nil, 0o600))
		}, "expected only " + providerName + "_1.2.3_SHA256SUMS"},
		{"an archive that doesn't match its checksum", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), zipOf(t, providerName+"_v1.2.3", "extra"), 0o600))
		}, "don't match their checksum"},
		{"an SBOM outside the checksums", unsigned, func(t *testing.T, dist string) {
			path := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS")
			raw, err := os.ReadFile(path) //nolint:gosec // the test's own file
			must(t, err)
			lines := slices.DeleteFunc(strings.Split(string(raw), "\n"), func(l string) bool { return strings.HasSuffix(l, "darwin_amd64.zip.sbom.json") })
			must(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600))
		}, "must cover exactly the five release archives"},
		{"an extra file in the checksums", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, "notes.txt"), []byte("x"), 0o600))
			rewriteSums(t, dist, "1.2.3", "x  notes.txt")
		}, "must cover exactly the five release archives"},
		{"no signature", env{}, nil, "missing detached signature"},
		{"a signature with no key to bind it to", env{}, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS.sig"), []byte("x"), 0o600))
		}, "GPG_KEY_FINGERPRINT is not set"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dist := releaseDist(t, "1.2.3")
			if c.breaks != nil {
				c.breaks(t, dist)
			}
			err := validateArtifactsIn(t, dist, c.e)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want one saying %q", err, c.want)
			}
		})
	}
}
