package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The Terraform and OpenTofu releases CI installs are pinned in
// ci/pinned-downloads.txt, and install-cli refuses any archive whose SHA-256
// isn't the pinned one. These tests hold the pins to the workflows and prove
// the refusal. make cli-pin, which writes the pins, is in internal/repocheck.

func readPins(t *testing.T) map[string]cliPin {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", pinnedDownloads))
	if err != nil {
		t.Fatal(err)
	}
	pins, err := readCLIPins(raw)
	if err != nil {
		t.Fatal(err)
	}
	return pins
}

// cliVersionsInWorkflows is every Terraform and OpenTofu version a workflow
// names, as "terraform 1.2.3", from the installer's environment and matrix lists.
func cliVersionsInWorkflows(workflows map[string]string) []string {
	var found []string
	for _, text := range workflows {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
			continue
		}
		var walk func(*yaml.Node)
		walk = func(node *yaml.Node) {
			if node == nil {
				return
			}
			if node.Kind == yaml.AliasNode {
				node = node.Alias
			}
			if node.Kind == yaml.MappingNode {
				for i := 0; i+1 < len(node.Content); i += 2 {
					key, value := node.Content[i], node.Content[i+1]
					if tool := strings.ToLower(strings.TrimSuffix(key.Value, "_VERSION")); (tool == "terraform" || tool == "tofu") && value.Kind == yaml.ScalarNode && strings.HasSuffix(key.Value, "_VERSION") && !strings.Contains(value.Value, "${{") {
						found = append(found, tool+" "+value.Value)
					}
					if (key.Value == "terraform" || key.Value == "tofu") && value.Kind == yaml.SequenceNode {
						for _, version := range value.Content {
							if version.Kind == yaml.ScalarNode {
								found = append(found, key.Value+" "+version.Value)
							}
						}
					}
				}
			}
			for _, child := range node.Content {
				walk(child)
			}
		}
		walk(&doc)
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// unpinnedCLIs is each version the workflows install that has no checksum
// for some platform, which install-cli would refuse.
func unpinnedCLIs(workflows map[string]string, pins map[string]cliPin) []string {
	var problems []string
	for _, nv := range cliVersionsInWorkflows(workflows) {
		pin, ok := pins[nv]
		if !ok {
			problems = append(problems, nv+" has no lines in "+pinnedDownloads)
			continue
		}
		for _, p := range cliPlatforms {
			if pin.sha256[p] == "" {
				problems = append(problems, fmt.Sprintf("%s has no SHA-256 for %s", nv, p))
			}
		}
	}
	return problems
}

func readWorkflowFiles(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "..", ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows: %v", err)
	}
	texts := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		texts[f] = string(raw)
	}
	return texts
}

func TestWorkflowCLIScalarIsComplete(t *testing.T) {
	t.Parallel()
	workflows := map[string]string{"ci.yml": "TERRAFORM_VERSION: \"1.15.5.1\"\nTOFU_VERSION: \"1.12.13 \"\n"}
	problems := unpinnedCLIs(workflows, readPins(t))
	for _, want := range []string{"terraform 1.15.5.1", "tofu 1.12.13 "} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, want+" has no lines") }) {
			t.Errorf("unpinned install input %q accepted with problems=%q", want, problems)
		}
	}
}

// Every Terraform and OpenTofu a workflow installs is pinned for every
// platform, and no CLI pin is left that nothing installs.
func TestEveryWorkflowCLIIsPinned(t *testing.T) {
	t.Parallel()
	workflows, pins := readWorkflowFiles(t), readPins(t)
	if problems := unpinnedCLIs(workflows, pins); len(problems) > 0 {
		t.Fatalf("workflows install CLIs without a checksum:\n%s", strings.Join(problems, "\n"))
	}
	used := cliVersionsInWorkflows(workflows)
	if len(used) < 4 {
		t.Fatalf("found only %q in the workflows, so the scan missed some", used)
	}
	for key, pin := range pins {
		if (pin.name == "terraform" || pin.name == "tofu") && !slices.Contains(used, key) {
			t.Errorf("%s pins %s, which no workflow installs. Remove it", pinnedDownloads, key)
		}
	}
}

func TestUnpinnedCLIsRefuse(t *testing.T) {
	t.Parallel()
	workflows, pins := readWorkflowFiles(t), readPins(t)
	for name, edit := range map[string]struct{ pattern, replace, want string }{
		"a matrix entry":       {`terraform: \["1\.16\.7"`, `terraform: ["1.16.6"`, "terraform 1.16.6 has no lines"},
		"an install input":     {`TOFU_VERSION: "1\.13\.11"`, `TOFU_VERSION: "1.13.10"`, "tofu 1.13.10 has no lines"},
		"a single-job version": {`TERRAFORM_VERSION: "1\.17\.3"`, `TERRAFORM_VERSION: "1.17.4"`, "terraform 1.17.4 has no lines"},
		"a prerelease input":   {`TERRAFORM_VERSION: "1\.17\.3"`, `TERRAFORM_VERSION: "1.17.3-rc.1"`, "terraform 1.17.3-rc.1 has no lines"},
		"an OpenTofu matrix":   {`tofu: \["1\.12\.13"`, `tofu: ["1.12.12"`, "tofu 1.12.12 has no lines"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			edited, changed := map[string]string{}, false
			for f, text := range workflows {
				if loc := regexp.MustCompile(edit.pattern).FindStringIndex(text); loc != nil && !changed {
					text, changed = text[:loc[0]]+edit.replace+text[loc[1]:], true
				}
				edited[f] = text
			}
			if !changed {
				t.Fatalf("%s matches nothing, so the case tests nothing", edit.pattern)
			}
			problems := unpinnedCLIs(edited, pins)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, edit.want) }) {
				t.Fatalf("no problem says %q: %q", edit.want, problems)
			}
		})
	}
	missing := map[string]cliPin{}
	for k, p := range pins {
		missing[k] = cliPin{name: p.name, version: p.version, sha256: map[string]string{"linux_amd64": p.sha256["linux_amd64"]}}
	}
	if p := unpinnedCLIs(workflows, missing); !slices.ContainsFunc(p, func(s string) bool { return strings.Contains(s, "no SHA-256 for darwin_arm64") }) {
		t.Fatalf("a pin missing a platform passed: %q", p)
	}
}

func TestReadCLIPinsRefusesAMalformedLine(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)
	good := "# a comment\n\nterraform 1.17.2 released 2026-11-01T12:00:00Z\n" +
		"terraform 1.17.2 linux_amd64 " + digest + "\n"
	pins, err := readCLIPins([]byte(good))
	if err != nil {
		t.Fatalf("a good file returned %v", err)
	}
	checksums := pins["terraform 1.17.2"].sha256
	if len(checksums) != 1 || checksums["linux_amd64"] != digest {
		t.Fatalf("checksums read as %v, want one linux_amd64 checksum", checksums)
	}
	for _, bad := range []string{
		"terraform 1.17.2 released 2026-11-01",
		"terraform 1.17.2 released",
		"terraform 1.17.2 linux_amd64 " + strings.Repeat("A", 64),
		"terraform 1.17.2 linux_amd64 " + strings.Repeat("a", 63),
		"terraform 1.17.2 " + strings.Repeat("a", 64),
		good + "terraform 1.17.2 linux_amd64 " + strings.Repeat("b", 64),
	} {
		if _, err := readCLIPins([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestReadCLIPinsRequiresPatchVersions(t *testing.T) {
	t.Parallel()
	for _, fields := range []string{
		"terraform 1.17/3 linux_amd64 " + strings.Repeat("a", 64),
		"terraform 1.17.3?extra linux_amd64 " + strings.Repeat("a", 64),
		"terraform 1.017.3 linux_amd64 " + strings.Repeat("a", 64),
		"tofu 1.13 linux_amd64 " + strings.Repeat("a", 64),
		"tofu 1.13.11-rc.1 released 2026-11-01T12:00:00Z",
	} {
		_, err := readCLIPins([]byte("# pins\n" + fields + "\n"))
		if err == nil || !strings.Contains(err.Error(), "ci/pinned-downloads.txt:2") || !strings.Contains(err.Error(), "version") {
			t.Errorf("pin %q returned %v, want a version error on line 2", fields, err)
		}
	}
}

func zipWith(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range []string{"LICENSE.txt", name} {
		fw, err := w.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(fw, content+" "+f); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// install-cli unpacks only an archive whose SHA-256 is the pinned one, from a
// download or the cache, and preserves the existing install when it isn't.
func TestInstallCLIRefusesAnArchiveThatIsNotPinned(t *testing.T) {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	pin := readPins(t)["terraform 1.17.3"]
	if pin.sha256[platform] == "" {
		t.Skipf("no terraform 1.17.3 pin for %s", platform)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ci"), 0o750); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("terraform 1.17.3 %s %s\n", platform, pin.sha256[platform])
	if err := os.WriteFile(filepath.Join(root, pinnedDownloads), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	t.Setenv("TOOLS_BIN", cacheDir)
	fixture := zipWith(t, "terraform", "not the real terraform")
	client := archiveFixture(t, pin.url(platform), func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write(fixture); err != nil {
			t.Error(err)
		}
	})
	// A binary an earlier run unpacked, and a cached archive that changed.
	if err := os.MkdirAll(filepath.Join(root, ".tools", "cli", "terraform-1.17.3"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".tools", "cli", "terraform-1.17.3", "terraform"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	sys := auditSystem{root: root, temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard, archiveClient: client}
	code, err := sys.installCLI([]string{"terraform", "1.17.3"})
	if code == 0 || err == nil || !strings.Contains(err.Error(), "want "+pin.sha256[platform]) {
		t.Fatalf("a download that isn't the pinned archive was accepted: exit %d, %v", code, err)
	}
	if raw, readErr := os.ReadFile(filepath.Join(root, ".tools", "cli", "terraform-1.17.3", "terraform")); readErr != nil || string(raw) != "old" {
		t.Fatalf("a refused archive replaced the old binary: %q, %v", raw, err)
	}
	cachedArchive := filepath.Join(cacheDir, pin.filename(platform))
	if _, statErr := os.Stat(cachedArchive); !os.IsNotExist(statErr) {
		t.Fatalf("a refused archive stayed in the cache, so the next run can't download it again: %v", statErr)
	}
	if writeErr := os.WriteFile(cachedArchive, []byte("stale archive"), 0o600); writeErr != nil {
		t.Fatal(err)
	}
	code, err = sys.installCLI([]string{"terraform", "1.17.3"})
	if code == 0 || err == nil || !strings.Contains(err.Error(), "want "+pin.sha256[platform]) {
		t.Fatalf("a cached archive that isn't pinned was accepted: exit %d, %v", code, err)
	}
	if _, statErr := os.Stat(cachedArchive); !os.IsNotExist(statErr) {
		t.Fatalf("a refused cached archive stayed in the cache, so the next run can't download it again: %v", statErr)
	}
	for _, args := range [][]string{{"terraform", "1.0.0"}, {"tofu", "1.17.3"}, {"vault", "1.17.3"}, {"terraform"}} {
		if code, err := sys.installCLI(args); code == 0 || err == nil {
			t.Errorf("install-cli %q was accepted", args)
		}
	}
}

func TestInstallCLIKeepsWorkingBinaryOnFailure(t *testing.T) {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	pin := readPins(t)["terraform 1.17.3"]
	if pin.sha256[platform] == "" {
		t.Skipf("no terraform 1.17.3 pin for %s", platform)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ci"), 0o750); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("terraform 1.17.3 %s %s\n", platform, pin.sha256[platform])
	if err := os.WriteFile(filepath.Join(root, pinnedDownloads), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	oldCLI := filepath.Join(root, ".tools", "cli", "terraform-1.17.3", "terraform")
	if err := os.MkdirAll(filepath.Dir(oldCLI), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldCLI, []byte("#!/bin/sh\nprintf 'working\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOOLS_BIN", t.TempDir())
	client := archiveFixture(t, pin.url(platform), func(w http.ResponseWriter, _ *http.Request) {
		output, err := exec.Command(oldCLI).CombinedOutput()
		if err != nil || string(output) != "working\n" {
			t.Errorf("old executable during download: %q, %v", output, err)
		}
		w.WriteHeader(http.StatusNotFound)
	})
	sys := auditSystem{root: root, temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard, archiveClient: client}
	code, err := sys.installCLI([]string{"terraform", "1.17.3"})
	if code == 0 || err == nil {
		t.Fatalf("failed reinstall exited %d, %v", code, err)
	}
	output, runErr := exec.Command(oldCLI).CombinedOutput()
	if runErr != nil || string(output) != "working\n" {
		t.Fatalf("old executable after failed download: %q, %v", output, runErr)
	}
}

func corruptZipCRC(t *testing.T, archive []byte, name string) []byte {
	t.Helper()
	corrupt := bytes.Clone(archive)
	for offset := 0; offset+46 <= len(corrupt); {
		i := bytes.Index(corrupt[offset:], []byte("PK\x01\x02"))
		if i < 0 {
			break
		}
		i += offset
		if i+46 > len(corrupt) {
			break
		}
		nameLen := int(binary.LittleEndian.Uint16(corrupt[i+28 : i+30]))
		extraLen := int(binary.LittleEndian.Uint16(corrupt[i+30 : i+32]))
		commentLen := int(binary.LittleEndian.Uint16(corrupt[i+32 : i+34]))
		end := i + 46 + nameLen + extraLen + commentLen
		if end > len(corrupt) {
			t.Fatal("truncated central ZIP entry")
		}
		if string(corrupt[i+46:i+46+nameLen]) == name {
			corrupt[i+16] ^= 0xff
			return corrupt
		}
		offset = end
	}
	t.Fatalf("no central ZIP entry for %s", name)
	return nil
}

func TestUnpackBinaryWritesOnlyTheCLI(t *testing.T) {
	t.Parallel()
	open := func() *os.Root {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return root
	}
	dir := open()
	archive := zipWith(t, "tofu", "fixture")
	if err := unpackBinary(archive, "tofu", dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir.Name())
	if err != nil || len(entries) != 1 || entries[0].Name() != "tofu" {
		t.Fatalf("unpacked %v, %v; want only tofu", entries, err)
	}
	info, err := entries[0].Info()
	if err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("tofu isn't executable: %v, %v", info, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir.Name(), "tofu"))
	if err != nil || string(raw) != "fixture tofu" {
		t.Fatalf("tofu contents %q, %v; want archived bytes", raw, err)
	}
	if unpackErr := unpackBinary(zipWith(t, "terraform", "fixture"), "tofu", open()); unpackErr == nil {
		t.Fatal("an archive without tofu was accepted")
	}

	corruptDir := open()
	if writeErr := os.WriteFile(filepath.Join(corruptDir.Name(), "tofu"), []byte("old"), 0o700); writeErr != nil {
		t.Fatal(err)
	}
	if unpackErr := unpackBinary(corruptZipCRC(t, archive, "tofu"), "tofu", corruptDir); unpackErr == nil {
		t.Fatal("an archive with a bad CRC was accepted")
	}
	raw, err = os.ReadFile(filepath.Join(corruptDir.Name(), "tofu"))
	if err != nil || string(raw) != "old" {
		t.Fatalf("bad CRC replaced the old executable: %q, %v", raw, err)
	}
}
