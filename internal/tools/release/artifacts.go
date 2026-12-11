package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const providerName = "terraform-provider-k0rdent"
const maxProviderBinarySize = 512 << 20

type releasePlatform struct {
	name, binarySuffix string
}

var releasePlatforms = []releasePlatform{
	{name: "darwin_amd64"},
	{name: "darwin_arm64"},
	{name: "linux_amd64"},
	{name: "linux_arm64"},
	{name: "windows_amd64", binarySuffix: ".exe"},
}

func validateArtifacts(root, dir string, e env, stdout *cliout.Writer) error {
	dist, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("%s does not exist", dir)
	}
	defer func() { _ = dist.Close() }()
	requireSignature := cmp.Or(e["REQUIRE_SIGNATURE"], "true")
	if !slices.Contains([]string{"true", "false"}, requireSignature) {
		return errors.New("REQUIRE_SIGNATURE must be true or false")
	}

	version, expected, err := verifyArchives(dist)
	if err != nil {
		return err
	}
	if want := e["EXPECTED_VERSION"]; want != "" && version != want {
		return fmt.Errorf("archives have version %s, expected %s", version, want)
	}
	checksums, data, err := verifyReleaseFiles(root, dist, version, expected, stdout)
	if err != nil {
		return err
	}
	if requireSignature == "true" {
		err = verifyReleaseSignature(dist, checksums, data, e)
	}
	if err != nil {
		return err
	}
	stdout.Printf("release artifact validation: verified %d archives, %s, and signature requirement=%s\n", len(releasePlatforms), checksums, requireSignature)
	return nil
}

func verifyArchives(dist *os.Root) (string, []string, error) {
	archives, err := fs.Glob(dist.FS(), providerName+"_*.zip")
	if err != nil {
		return "", nil, err
	}
	if len(archives) != len(releasePlatforms) {
		return "", nil, fmt.Errorf("expected %d provider archives, found %d\n  %s", len(releasePlatforms), len(archives), strings.Join(archives, "\n  "))
	}

	var version string
	var expected []string
	for _, platform := range releasePlatforms {
		name, resolved, err := verifyPlatformArchive(dist, archives, platform, version)
		if err != nil {
			return "", nil, err
		}
		version = resolved
		expected = append(expected, name, name+".sbom.json")
	}
	return version, expected, nil
}

func platformArchive(archives []string, platform string) (name, version string, err error) {
	suffix := "_" + platform + ".zip"
	matches := slices.DeleteFunc(slices.Clone(archives), func(archive string) bool {
		return !strings.HasSuffix(strings.TrimPrefix(archive, providerName+"_"), suffix)
	})
	if len(matches) != 1 {
		return "", "", fmt.Errorf("expected one archive for %s", platform)
	}
	name = matches[0]
	version = strings.TrimSuffix(strings.TrimPrefix(name, providerName+"_"), suffix)
	if version == "" {
		return "", "", fmt.Errorf("could not determine version from %s", name)
	}
	return name, version, nil
}

func verifyPlatformArchive(dist *os.Root, archives []string, platform releasePlatform, version string) (string, string, error) {
	name, resolved, err := platformArchive(archives, platform.name)
	if err != nil {
		return "", "", err
	}
	if expected := cmp.Or(version, resolved); resolved != expected {
		return "", "", fmt.Errorf("%s has version %s, expected %s", name, resolved, expected)
	}
	sbom := name + ".sbom.json"
	if info, err := dist.Stat(sbom); err != nil || !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("missing %s", sbom)
	}
	binary := providerName + "_v" + resolved + platform.binarySuffix
	return name, resolved, verifyArchive(dist, name, binary)
}

var providerBinary = regexp.MustCompile(`^` + regexp.QuoteMeta(providerName) + `_v.+(\.exe)?$`)

func verifyArchive(dist *os.Root, name, binary string) error {
	archive, err := dist.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = archive.Close() }()
	info, err := archive.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(archive, info.Size())
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	var binaries []string
	for _, f := range zr.File {
		if !providerBinary.MatchString(f.Name) {
			continue
		}
		if !f.Mode().IsRegular() || f.UncompressedSize64 == 0 {
			return fmt.Errorf("%s: %s is not a regular nonempty file", name, f.Name)
		}
		if f.UncompressedSize64 > maxProviderBinarySize {
			return fmt.Errorf("%s: %s declares %d uncompressed bytes, over the %d-byte limit", name, f.Name, f.UncompressedSize64, maxProviderBinarySize)
		}
		provider, err := f.Open()
		if err != nil {
			return fmt.Errorf("%s: open %s: %w", name, f.Name, err)
		}
		read, readErr := io.Copy(io.Discard, io.LimitReader(provider, maxProviderBinarySize+1))
		closeErr := provider.Close()
		if read > maxProviderBinarySize {
			readErr = fmt.Errorf("provider exceeds the %d-byte limit", maxProviderBinarySize)
		}
		if err := errors.Join(readErr, closeErr); err != nil {
			return fmt.Errorf("%s: read %s: %w", name, f.Name, err)
		}
		binaries = append(binaries, f.Name)
	}
	if !slices.Equal(binaries, []string{binary}) {
		return fmt.Errorf("%s does not contain %s", name, binary)
	}
	return nil
}

func verifyReleaseFiles(root string, dist *os.Root, version string, expected []string, stdout *cliout.Writer) (string, []byte, error) {
	manifest := providerName + "_" + version + "_manifest.json"
	if err := verifyRegistryManifest(root, dist, manifest); err != nil {
		return "", nil, err
	}

	checksums := providerName + "_" + version + "_SHA256SUMS"
	sums, err := fs.Glob(dist.FS(), providerName+"_*_SHA256SUMS")
	if err != nil {
		return "", nil, err
	}
	if !slices.Equal(sums, []string{checksums}) {
		return "", nil, fmt.Errorf("expected only %s", checksums)
	}
	raw, err := dist.ReadFile(checksums)
	if err != nil {
		return "", nil, err
	}
	entries, err := releaseChecksumEntries(raw, checksums, append(expected, manifest))
	if err != nil {
		return "", nil, err
	}
	return checksums, raw, verifyChecksums(dist, checksums, entries, stdout)
}

func verifyRegistryManifest(root string, dist *os.Root, manifest string) error {
	repo, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()
	got, err := dist.ReadFile(manifest)
	committed, cerr := repo.ReadFile("terraform-registry-manifest.json")
	if errors.Join(err, cerr) != nil || !bytes.Equal(got, committed) {
		return fmt.Errorf("%s is missing or differs from terraform-registry-manifest.json", manifest)
	}
	return nil
}

func verifyReleaseSignature(dist *os.Root, checksums string, data []byte, e env) error {
	signature := checksums + ".sig"
	signed, err := dist.ReadFile(signature)
	if err != nil {
		return fmt.Errorf("missing detached signature %s: %w", signature, err)
	}
	if e["GPG_KEY_FINGERPRINT"] == "" {
		return errors.New("GPG_KEY_FINGERPRINT is not set, so the signature cannot be bound to the release key")
	}
	// A bare --verify accepts any key, so match VALIDSIG to the release subkey or primary.
	fingerprint := strings.ToUpper(strings.ReplaceAll(e["GPG_KEY_FINGERPRINT"], " ", ""))
	status, err := verifyDetachedSignature(signed, data, e)
	if err != nil || !validSig(status, fingerprint) {
		return fmt.Errorf("%s does not carry a valid signature from %s", signature, fingerprint)
	}
	return nil
}

func verifyDetachedSignature(signature, data []byte, e env) ([]byte, error) {
	dir, err := os.MkdirTemp("", "k0rdent-release-signature-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	stage, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stage.Close() }()
	if err := stage.WriteFile("signature", signature, 0o600); err != nil {
		return nil, err
	}

	cmd := exec.Command("gpg", "--batch", "--status-fd=1", "--verify", "signature", "-")
	cmd.Dir, cmd.Env = dir, e.List()
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Output()
}

func validSig(status []byte, fingerprint string) bool {
	return validSigFields(status, func(f []string) bool { return f[2] == fingerprint || f[len(f)-1] == fingerprint }) != nil
}

func validSigFields(status []byte, ok func(f []string) bool) []string {
	for _, line := range strings.Split(string(status), "\n") {
		f := strings.Fields(line)
		if len(f) > 2 && f[0] == "[GNUPG:]" && f[1] == "VALIDSIG" && ok(f) {
			return f
		}
	}
	return nil
}

type releaseChecksum struct {
	name, digest string
}

func releaseChecksumEntries(raw []byte, name string, expected []string) ([]releaseChecksum, error) {
	var entries []releaseChecksum
	var listed []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			continue
		}
		file := strings.TrimPrefix(fields[1], "*")
		listed = append(listed, file)
		entries = append(entries, releaseChecksum{name: file, digest: strings.ToLower(fields[0])})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	slices.Sort(listed)
	slices.Sort(expected)
	if !slices.Equal(listed, expected) {
		return nil, fmt.Errorf("%s must cover exactly the five release archives, their five SBOMs and the registry manifest\nwant:\n  %s\nlisted:\n  %s",
			name, strings.Join(expected, "\n  "), strings.Join(listed, "\n  "))
	}
	return entries, nil
}

func verifyChecksums(dist *os.Root, name string, entries []releaseChecksum, stdout *cliout.Writer) error {
	failed := 0
	for _, entry := range entries {
		sum, err := releaseDigest(dist, entry.name)
		if err != nil || sum != entry.digest {
			stdout.Printf("%s: FAILED\n", entry.name)
			failed++
			continue
		}
		stdout.Printf("%s: OK\n", entry.name)
	}
	if failed > 0 {
		return fmt.Errorf("%d file(s) in %s don't match their checksum", failed, name)
	}
	return nil
}

func releaseDigest(dist *os.Root, name string) (string, error) {
	file, err := dist.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	_, err = io.Copy(digest, file)
	return hex.EncodeToString(digest.Sum(nil)), err
}
