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

	commit := e["TAG_COMMIT"]
	if commit != "" && !proofCommit.MatchString(commit) {
		return errors.New("expected a full tag commit SHA")
	}
	tree, err := releaseTree(root, cmp.Or(commit, "HEAD"))
	if err != nil {
		return err
	}
	docs := releaseDocuments{root: root, tree: tree, files: make(map[string][]byte)}
	version, expected, err := verifyArchives(dist, e["COMPARE_RELEASE_BINARIES"] == "true", docs)
	if err != nil {
		return err
	}
	if want := e["EXPECTED_VERSION"]; want != "" && version != want {
		return fmt.Errorf("archives have version %s, expected %s", version, want)
	}
	checksums, data, err := verifyReleaseFiles(root, dist, version, e["REGISTRY_MANIFEST_SHA256"], expected, stdout)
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

func verifyArchives(dist *os.Root, compareBinaries bool, docs releaseDocuments) (string, []string, error) {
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
		name, resolved, err := verifyPlatformArchive(dist, archives, platform, version, compareBinaries, docs)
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

func verifyPlatformArchive(dist *os.Root, archives []string, platform releasePlatform, version string, compareBinary bool, docs releaseDocuments) (string, string, error) {
	name, resolved, err := platformArchive(archives, platform.name)
	if err != nil {
		return "", "", err
	}
	if expected := cmp.Or(version, resolved); resolved != expected {
		return "", "", fmt.Errorf("%s has version %s, expected %s", name, resolved, expected)
	}
	sbom := name + ".sbom.json"
	if info, statErr := dist.Stat(sbom); statErr != nil || !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("missing %s", sbom)
	}
	binary := providerName + "_v" + resolved + platform.binarySuffix
	var digest string
	if compareBinary {
		digest, err = platformBinaryDigest(dist, platform.name, binary)
		if err != nil {
			return "", "", err
		}
	}
	return name, resolved, verifyArchive(dist, name, binary, digest, docs)
}

func verifyArchive(dist *os.Root, name, binary, expectedDigest string, docs releaseDocuments) error {
	archive, err := dist.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = archive.Close() }()
	info, err := archive.Stat()
	if err != nil {
		return err
	}
	if err = verifyZIPLayout(archive, info.Size()); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	zr, err := zip.NewReader(archive, info.Size())
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	var foundBinary bool
	for _, f := range zr.File {
		if f.Name != binary {
			if err = verifyDocumentMember(name, f, docs); err != nil {
				return err
			}
			continue
		}
		if err = verifyProviderBinary(name, f, expectedDigest); err != nil {
			return err
		}
		foundBinary = true
	}
	if !foundBinary {
		return fmt.Errorf("%s does not contain %s", name, binary)
	}
	return nil
}

// The workflow checkout can differ from the tag. Read each document once
// from the pinned tree and reuse its bytes across platforms.
type releaseDocuments struct {
	root, tree string
	files      map[string][]byte
}

func (d releaseDocuments) read(name string) ([]byte, error) {
	if data, ok := d.files[name]; ok {
		return data, nil
	}
	data, err := proofBlob(d.root, d.tree, name)
	if err != nil {
		return nil, fmt.Errorf("read %s from release tree %s: %w", name, d.tree, err)
	}
	d.files[name] = data
	return data, nil
}

func verifyDocumentMember(archive string, f *zip.File, docs releaseDocuments) error {
	switch f.Name {
	case "CHANGELOG.md", "LICENSE", "README.md":
	default:
		return fmt.Errorf("%s: unexpected archive member %q", archive, f.Name)
	}
	if mode := f.Mode(); !mode.IsRegular() || mode.Perm()&0o111 != 0 {
		return fmt.Errorf("%s: %s is not a non-executable regular file", archive, f.Name)
	}
	want, err := docs.read(f.Name)
	if err != nil {
		return fmt.Errorf("%s: %w", archive, err)
	}
	member, err := f.Open()
	if err != nil {
		return fmt.Errorf("%s: open %s: %w", archive, f.Name, err)
	}
	got, readErr := io.ReadAll(io.LimitReader(member, int64(len(want))+1))
	if err = errors.Join(readErr, member.Close()); err != nil {
		return fmt.Errorf("%s: read %s: %w", archive, f.Name, err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%s: %s differs from the release tree", archive, f.Name)
	}
	return nil
}

// verifyProviderBinary reads the provider within the size limit and, when
// expectedDigest is set, requires the scanned binary's SHA-256.
func verifyProviderBinary(archive string, f *zip.File, expectedDigest string) error {
	if !f.Mode().IsRegular() || f.UncompressedSize64 == 0 {
		return fmt.Errorf("%s: %s is not a regular nonempty file", archive, f.Name)
	}
	if f.UncompressedSize64 > maxProviderBinarySize {
		return fmt.Errorf("%s: %s declares %d uncompressed bytes, over the %d-byte limit", archive, f.Name, f.UncompressedSize64, maxProviderBinarySize)
	}
	provider, err := f.Open()
	if err != nil {
		return fmt.Errorf("%s: open %s: %w", archive, f.Name, err)
	}
	digest := sha256.New()
	read, readErr := io.Copy(digest, io.LimitReader(provider, maxProviderBinarySize+1))
	closeErr := provider.Close()
	if read > maxProviderBinarySize {
		readErr = fmt.Errorf("provider exceeds the %d-byte limit", maxProviderBinarySize)
	}
	if err = errors.Join(readErr, closeErr); err != nil {
		return fmt.Errorf("%s: read %s: %w", archive, f.Name, err)
	}
	if expectedDigest != "" && hex.EncodeToString(digest.Sum(nil)) != expectedDigest {
		return fmt.Errorf("%s: %s differs from the scanned binary", archive, f.Name)
	}
	return nil
}

func verifyReleaseFiles(root string, dist *os.Root, version, registryDigest string, expected []string, stdout *cliout.Writer) (string, []byte, error) {
	manifest := providerName + "_" + version + "_manifest.json"
	if err := verifyRegistryManifest(root, dist, manifest, registryDigest); err != nil {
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

func verifyRegistryManifest(root string, dist *os.Root, manifest, wantDigest string) error {
	got, err := dist.ReadFile(manifest)
	if err != nil {
		return err
	}
	if wantDigest != "" {
		if fmt.Sprintf("%x", sha256.Sum256(got)) != wantDigest {
			return fmt.Errorf("%s differs from the tagged terraform-registry-manifest.json", manifest)
		}
		return nil
	}
	repo, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()
	committed, err := repo.ReadFile("terraform-registry-manifest.json")
	if err != nil || !bytes.Equal(got, committed) {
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
	fingerprint := strings.ToUpper(strings.ReplaceAll(e["GPG_KEY_FINGERPRINT"], " ", ""))
	if err := verifyDetachedSignature(signed, data, fingerprint, e); err != nil {
		return fmt.Errorf("%s does not carry a valid signature from %s", signature, fingerprint)
	}
	return nil
}

type releaseChecksum struct {
	name, digest string
}

var releaseChecksumLine = regexp.MustCompile(`^([0-9A-Fa-f]{64}) ([ *])(.+)$`)

func releaseChecksumEntries(raw []byte, name string, expected []string) ([]releaseChecksum, error) {
	var entries []releaseChecksum
	var listed []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for line := 1; scanner.Scan(); line++ {
		fields := releaseChecksumLine.FindStringSubmatch(scanner.Text())
		if fields == nil {
			return nil, fmt.Errorf("%s:%d: improperly formatted", name, line)
		}
		file := fields[3]
		listed = append(listed, file)
		entries = append(entries, releaseChecksum{name: file, digest: strings.ToLower(fields[1])})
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
