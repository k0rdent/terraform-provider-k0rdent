package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/crc32"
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
	testGit(t, root, "init", "-q")
	for _, name := range []string{"CHANGELOG.md", "LICENSE", "README.md"} {
		must(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	testGit(t, root, "add", "CHANGELOG.md", "LICENSE", "README.md")
	testGit(t, root, "commit", "-qm", "Release documents")
	var sums []string
	add := func(name string, body []byte) {
		if err := os.WriteFile(filepath.Join(dist, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		sums = append(sums, hex.EncodeToString(sum[:])+"  "+name)
	}
	for _, platform := range releasePlatforms {
		binary := providerName + "_v" + version + platform.binarySuffix
		name := fmt.Sprintf("%s_%s_%s.zip", providerName, version, platform.name)
		add(name, zipOf(t, binary, "CHANGELOG.md", "LICENSE", "README.md"))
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

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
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
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range append(strings.Split(strings.TrimSpace(string(raw)), "\n"), extra...) {
		name := strings.Fields(line)[len(strings.Fields(line))-1]
		body, err := os.ReadFile(filepath.Join(dist, name))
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
// registry. The signature cases need gpg and run in TestReleaseArtifactsSignatureKey.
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
		{"no release directory", unsigned, func(_ *testing.T, dist string) { _ = os.RemoveAll(dist) }, "does not exist"},
		{"REQUIRE_SIGNATURE neither true nor false", env{"REQUIRE_SIGNATURE": "yes"}, nil, "REQUIRE_SIGNATURE must be true or false"},
		{"an archive missing", unsigned, func(_ *testing.T, dist string) { _ = os.Remove(filepath.Join(dist, zipName("linux_arm64"))) }, "expected 5 provider archives, found 4"},
		{"an archive for a platform the release doesn't ship", unsigned, func(t *testing.T, dist string) {
			must(t, os.Rename(filepath.Join(dist, zipName("windows_amd64")), filepath.Join(dist, zipName("freebsd_amd64"))))
		}, "expected one archive for windows_amd64"},
		{"two versions in one release", unsigned, func(t *testing.T, dist string) {
			must(t, os.Rename(filepath.Join(dist, zipName("linux_arm64")), filepath.Join(dist, providerName+"_1.2.4_linux_arm64.zip")))
		}, "has version 1.2.4, expected 1.2.3"},
		{"an SBOM missing", unsigned, func(_ *testing.T, dist string) {
			_ = os.Remove(filepath.Join(dist, zipName("darwin_arm64")+".sbom.json"))
		}, "missing " + zipName("darwin_arm64") + ".sbom.json"},
		{"an archive without its binary", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), zipOf(t, "README.md"), 0o600))
		}, "does not contain " + providerName + "_v1.2.3"},
		{"an additional provider member", unsigned, func(t *testing.T, dist string) {
			raw := zipOf(t, providerName+"_v1.2.3", "terraform-provider-a")
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), raw, 0o600))
			rewriteSums(t, dist, "1.2.3")
		}, `unexpected archive member "terraform-provider-a"`},
		{"an executable readme", unsigned, func(t *testing.T, dist string) {
			var raw bytes.Buffer
			archive := zip.NewWriter(&raw)
			binary, err := archive.Create(providerName + "_v1.2.3")
			must(t, err)
			_, err = binary.Write([]byte("provider fixture"))
			must(t, err)
			header := &zip.FileHeader{Name: "README.md"}
			header.SetMode(0o755)
			readme, err := archive.CreateHeader(header)
			must(t, err)
			_, err = readme.Write([]byte("readme fixture"))
			must(t, err)
			must(t, archive.Close())
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), raw.Bytes(), 0o600))
			rewriteSums(t, dist, "1.2.3")
		}, "README.md is not a non-executable regular file"},
		{"an archive declaring an oversized provider", unsigned, func(t *testing.T, dist string) {
			var raw bytes.Buffer
			archive := zip.NewWriter(&raw)
			entry, err := archive.CreateRaw(&zip.FileHeader{
				Name: providerName + "_v1.2.3", Method: zip.Store,
				CompressedSize64: 1, UncompressedSize64: maxProviderBinarySize + 1,
				CRC32: crc32.ChecksumIEEE([]byte("x")),
			})
			must(t, err)
			_, err = entry.Write([]byte("x"))
			must(t, err)
			must(t, archive.Close())
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), raw.Bytes(), 0o600))
		}, "uncompressed bytes"},
		{"a windows binary without .exe", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("windows_amd64")), zipOf(t, providerName+"_v1.2.3"), 0o600))
		}, `unexpected archive member "terraform-provider-k0rdent_v1.2.3"`},
		{"another version than expected", env{"REQUIRE_SIGNATURE": "false", "EXPECTED_VERSION": "1.2.4"}, nil, "archives have version 1.2.3, expected 1.2.4"},
		{"a manifest that isn't the committed one", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, providerName+"_1.2.3_manifest.json"), []byte("{}"), 0o600))
			rewriteSums(t, dist, "1.2.3")
		}, "differs from terraform-registry-manifest.json"},
		{"a second checksums file", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, providerName+"_1.2.2_SHA256SUMS"), nil, 0o600))
		}, "expected only " + providerName + "_1.2.3_SHA256SUMS"},
		{"an archive that doesn't match its checksum", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("linux_amd64")), zipOf(t, providerName+"_v1.2.3"), 0o600))
		}, "don't match their checksum"},
		{"an SBOM that doesn't match its checksum", unsigned, func(t *testing.T, dist string) {
			must(t, os.WriteFile(filepath.Join(dist, zipName("darwin_arm64")+".sbom.json"), []byte(`{"altered":true}`), 0o600))
		}, "don't match their checksum"},
		{"a checksum without its mode delimiter", unsigned, func(t *testing.T, dist string) {
			path := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS")
			raw := strings.Replace(string(readFile(t, path)), "  ", " ", 1)
			must(t, os.WriteFile(path, []byte(raw), 0o600))
		}, "SHA256SUMS:1: improperly formatted"},
		{"an SBOM outside the checksums", unsigned, func(t *testing.T, dist string) {
			path := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS")
			raw, err := os.ReadFile(path)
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

func TestReleaseArtifactsCheckTaggedDocuments(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"CHANGELOG.md", "LICENSE", "README.md"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dist := releaseDist(t, "1.2.3")
			root := filepath.Dir(dist)
			e := env{"REQUIRE_SIGNATURE": "false", "TAG_COMMIT": testGit(t, root, "rev-parse", "HEAD")}
			// The workflow checkout can be newer than the release commit.
			changed := []byte(name)
			changed[0] ^= 1
			must(t, os.WriteFile(filepath.Join(root, name), changed, 0o600))
			testGit(t, root, "commit", "-qam", "Update document")
			must(t, validateArtifactsIn(t, dist, e))

			const archive = providerName + "_1.2.3_linux_amd64.zip"
			var raw bytes.Buffer
			w := zip.NewWriter(&raw)
			for _, member := range []string{layoutBinary, "CHANGELOG.md", "LICENSE", "README.md"} {
				f, err := w.Create(member)
				must(t, err)
				body := []byte(member)
				if member == name {
					body = changed
				}
				_, err = f.Write(body)
				must(t, err)
			}
			must(t, w.Close())
			must(t, os.WriteFile(filepath.Join(dist, archive), raw.Bytes(), 0o600))
			rewriteSums(t, dist, "1.2.3")
			err := validateArtifactsIn(t, dist, e)
			if err == nil || !strings.Contains(err.Error(), archive+": "+name+" differs") {
				t.Fatalf("expected a mismatch for %s in %s, got %v", name, archive, err)
			}
		})
	}
}

func TestReleaseArtifactsRejectCorruptProvider(t *testing.T) {
	t.Parallel()
	dist := releaseDist(t, "1.2.3")
	name := providerName + "_1.2.3_linux_amd64.zip"
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	header := &zip.FileHeader{Name: providerName + "_v1.2.3", Method: zip.Store}
	provider, err := zw.CreateHeader(header)
	must(t, err)
	_, err = provider.Write([]byte("provider payload that will be corrupted"))
	must(t, err)
	readme, err := zw.Create("README.md")
	must(t, err)
	_, err = readme.Write([]byte("readme"))
	must(t, err)
	must(t, zw.Close())
	raw := archive.Bytes()
	offset := bytes.Index(raw, []byte("provider payload that will be corrupted"))
	if offset < 0 {
		t.Fatal("stored provider payload not found")
	}
	raw[offset] ^= 0xff
	must(t, os.WriteFile(filepath.Join(dist, name), raw, 0o600))
	rewriteSums(t, dist, "1.2.3")

	err = validateArtifactsIn(t, dist, env{"REQUIRE_SIGNATURE": "false"})
	if err == nil || !strings.Contains(err.Error(), "checksum error") {
		t.Fatalf("error %v, want corrupt provider checksum error", err)
	}
}

func TestReleaseChecksumEntriesRejectMalformedLine(t *testing.T) {
	t.Parallel()
	expected := []string{"archive.zip", "archive.zip.sbom.json"}
	raw := strings.Repeat("0", 64) + "  archive.zip\n" +
		strings.Repeat("1", 64) + "  archive.zip.sbom.json\nmalformed\n"

	_, err := releaseChecksumEntries([]byte(raw), "release_SHA256SUMS", expected)
	if err == nil || !strings.Contains(err.Error(), "release_SHA256SUMS:3") {
		t.Fatalf("error %v, want the manifest name and malformed line number", err)
	}
}

func TestReleaseArtifactsRejectLinksOutsideTheRelease(t *testing.T) {
	t.Parallel()
	const prefix = providerName + "_1.2.3"
	for _, tc := range []struct {
		name string
		file string
	}{
		{"archive", prefix + "_linux_amd64.zip"},
		{"SBOM", prefix + "_linux_amd64.zip.sbom.json"},
		{"registry manifest", prefix + "_manifest.json"},
		{"checksums", prefix + "_SHA256SUMS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dist := releaseDist(t, "1.2.3")
			original := filepath.Join(dist, tc.file)
			outside := filepath.Join(filepath.Dir(dist), "outside")
			must(t, os.Rename(original, outside))
			must(t, os.Symlink("../outside", original))

			if err := validateArtifactsIn(t, dist, env{"REQUIRE_SIGNATURE": "false"}); err == nil {
				t.Fatal("validation accepted the release file outside the artifact directory")
			}
		})
	}
}

func TestReleaseArtifactsCheckCoverageBeforeOpeningListedFiles(t *testing.T) {
	t.Parallel()
	dist := releaseDist(t, "1.2.3")
	checksums := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS")
	payload := string(readFile(t, checksums)) + strings.Repeat("0", 64) + "  ../extra\n"
	must(t, os.WriteFile(checksums, []byte(payload), 0o600))

	err := validateArtifactsIn(t, dist, env{"REQUIRE_SIGNATURE": "false"})
	if err == nil || !strings.Contains(err.Error(), "must cover exactly the five release archives") {
		t.Fatalf("got %v, want the coverage error before reading the extra path", err)
	}
}

func TestReleaseArtifactsAllowAnInternalRelativeLink(t *testing.T) {
	t.Parallel()
	dist := releaseDist(t, "1.2.3")
	archive := filepath.Join(dist, providerName+"_1.2.3_linux_amd64.zip")
	must(t, os.Rename(archive, filepath.Join(dist, "same-release-copy")))
	must(t, os.Symlink("same-release-copy", archive))

	if err := validateArtifactsIn(t, dist, env{"REQUIRE_SIGNATURE": "false"}); err != nil {
		t.Fatalf("a relative archive link within the release directory was refused: %v", err)
	}
}

func TestReleaseArtifactsRejectADetachedSignatureOutsideTheRelease(t *testing.T) {
	t.Parallel()
	dist := releaseDist(t, "1.2.3")
	outside := filepath.Join(filepath.Dir(dist), "outside-signature")
	must(t, os.WriteFile(outside, []byte("detached signature fixture"), 0o600))
	signature := filepath.Join(dist, providerName+"_1.2.3_SHA256SUMS.sig")
	must(t, os.Symlink("../outside-signature", signature))

	err := validateArtifactsIn(t, dist, env{})
	if err == nil || !strings.Contains(err.Error(), "missing detached signature") {
		t.Fatalf("got %v, want a missing detached signature error before using a keyring", err)
	}
}
