package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

const providerName = "terraform-provider-k0rdent"

// releasePlatforms are the archives .goreleaser.yaml builds, one each.
// TestReleasePlatformsAgree in internal/repocheck holds it, the goreleaser
// builds and the Makefile's RELEASE_PLATFORMS to one list.
var releasePlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64", "windows_amd64"}

// validateArtifacts checks a release in dir: one archive per platform, all of
// one version, each holding only its binary and with its SBOM beside it, the
// registry manifest as committed, and one SHA256SUMS that covers exactly
// those and verifies. EXPECTED_VERSION pins the version. With
// REQUIRE_SIGNATURE=true, the default, the checksums carry a valid signature
// from GPG_KEY_FINGERPRINT. It reads terraform-registry-manifest.json from
// root, the repository.
func validateArtifacts(root, dir string, e env, stdout io.Writer) error {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("%s does not exist", dir)
	}
	requireSignature := e["REQUIRE_SIGNATURE"]
	if requireSignature == "" {
		requireSignature = "true"
	}
	if requireSignature != "true" && requireSignature != "false" {
		return errors.New("REQUIRE_SIGNATURE must be true or false")
	}

	archives, err := filepath.Glob(filepath.Join(dir, providerName+"_*.zip"))
	if err != nil {
		return err
	}
	if len(archives) != len(releasePlatforms) {
		names := make([]string, len(archives))
		for i, a := range archives {
			names[i] = "  " + filepath.Base(a)
		}
		return fmt.Errorf("expected %d provider archives, found %d\n%s", len(releasePlatforms), len(archives), strings.Join(names, "\n"))
	}

	version := ""
	var expected []string
	for _, platform := range releasePlatforms {
		var matches []string
		if matches, err = filepath.Glob(filepath.Join(dir, providerName+"_*_"+platform+".zip")); err != nil {
			return err
		}
		if len(matches) != 1 {
			return fmt.Errorf("expected one archive for %s", platform)
		}
		name := filepath.Base(matches[0])
		v := strings.TrimSuffix(strings.TrimPrefix(name, providerName+"_"), "_"+platform+".zip")
		if v == "" || v == name {
			return fmt.Errorf("could not determine version from %s", name)
		}
		if version == "" {
			version = v
		} else if v != version {
			return fmt.Errorf("%s has version %s, expected %s", name, v, version)
		}
		expected = append(expected, name)

		// Each SBOM is in the signed checksums with its archive. One outside
		// them reads as provenance and carries none.
		sbom := name + ".sbom.json"
		if info, serr := os.Stat(filepath.Join(dir, sbom)); serr != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("missing %s", sbom)
		}
		expected = append(expected, sbom)

		binary := providerName + "_v" + version
		if strings.HasPrefix(platform, "windows_") {
			binary += ".exe"
		}
		zr, zerr := zip.OpenReader(matches[0])
		if zerr != nil {
			return fmt.Errorf("%s: %w", name, zerr)
		}
		var binaries []string
		providerBinary := regexp.MustCompile(`^` + regexp.QuoteMeta(providerName) + `_v.+(\.exe)?$`)
		for _, f := range zr.File {
			if providerBinary.MatchString(f.Name) {
				binaries = append(binaries, f.Name)
			}
		}
		_ = zr.Close()
		if len(binaries) != 1 || binaries[0] != binary {
			return fmt.Errorf("%s does not contain %s", name, binary)
		}
	}

	if want := e["EXPECTED_VERSION"]; want != "" && version != want {
		return fmt.Errorf("archives have version %s, expected %s", version, want)
	}

	manifest := providerName + "_" + version + "_manifest.json"
	got, err := os.ReadFile(filepath.Join(dir, manifest))                                   //nolint:gosec // a file in the release directory
	committed, cerr := os.ReadFile(filepath.Join(root, "terraform-registry-manifest.json")) //nolint:gosec // the repository's own file
	if err != nil || cerr != nil || !bytes.Equal(got, committed) {
		return fmt.Errorf("%s is missing or differs from terraform-registry-manifest.json", manifest)
	}
	expected = append(expected, manifest)

	checksums := providerName + "_" + version + "_SHA256SUMS"
	sums, err := filepath.Glob(filepath.Join(dir, providerName+"_*_SHA256SUMS"))
	if err != nil {
		return err
	}
	if len(sums) != 1 || filepath.Base(sums[0]) != checksums {
		return fmt.Errorf("expected only %s", checksums)
	}
	listed, err := verifyChecksums(dir, checksums, stdout)
	if err != nil {
		return err
	}
	slices.Sort(listed)
	slices.Sort(expected)
	if !slices.Equal(listed, expected) {
		return fmt.Errorf("%s must cover exactly the five release archives, their five SBOMs and the registry manifest\nwant:\n  %s\nlisted:\n  %s",
			checksums, strings.Join(expected, "\n  "), strings.Join(listed, "\n  "))
	}

	if requireSignature == "true" {
		signature := filepath.Join(dir, checksums+".sig")
		if _, err := os.Stat(signature); err != nil {
			return fmt.Errorf("missing detached signature %s", filepath.Base(signature))
		}
		// A bare --verify passes for any key in the keyring, so the VALIDSIG
		// status line is matched against the release key: its first field is
		// the signing subkey, its last the primary key.
		if e["GPG_KEY_FINGERPRINT"] == "" {
			return errors.New("GPG_KEY_FINGERPRINT is not set, so the signature cannot be bound to the release key")
		}
		fingerprint := strings.ToUpper(strings.ReplaceAll(e["GPG_KEY_FINGERPRINT"], " ", ""))
		// gpg exits non-zero for a bad signature, and its status lines say
		// which.
		status, _ := quiet.Run(e.list(), "", "gpg", "--batch", "--status-fd=1", "--verify", signature, filepath.Join(dir, checksums))
		if !validSig([]byte(status), fingerprint) {
			return fmt.Errorf("%s does not carry a valid signature from %s", filepath.Base(signature), fingerprint)
		}
	}

	fmt.Fprintf(stdout, "release artifact validation: verified %d archives, %s, and signature requirement=%s\n", len(archives), checksums, requireSignature)
	return nil
}

// validSig is whether gpg's status lines hold a VALIDSIG whose signing key or
// primary key is fingerprint.
func validSig(status []byte, fingerprint string) bool {
	for _, line := range strings.Split(string(status), "\n") {
		f := strings.Fields(line)
		if len(f) > 2 && f[0] == "[GNUPG:]" && f[1] == "VALIDSIG" && (f[2] == fingerprint || f[len(f)-1] == fingerprint) {
			return true
		}
	}
	return false
}

// verifyChecksums checks every file the SHA256SUMS file in dir lists, as
// sha256sum --check does, and returns their names.
func verifyChecksums(dir, name string, stdout io.Writer) ([]string, error) {
	f, err := os.Open(filepath.Join(dir, name)) //nolint:gosec // a file in the release directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var listed []string
	failed := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			continue
		}
		file := strings.TrimPrefix(fields[1], "*")
		listed = append(listed, file)
		raw, err := os.ReadFile(filepath.Join(dir, file)) //nolint:gosec // a file the checksums name
		sum := sha256.Sum256(raw)
		if err != nil || hex.EncodeToString(sum[:]) != strings.ToLower(fields[0]) {
			fmt.Fprintf(stdout, "%s: FAILED\n", file)
			failed++
			continue
		}
		fmt.Fprintf(stdout, "%s: OK\n", file)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if failed > 0 {
		return nil, fmt.Errorf("%d file(s) in %s don't match their checksum", failed, name)
	}
	return listed, nil
}
