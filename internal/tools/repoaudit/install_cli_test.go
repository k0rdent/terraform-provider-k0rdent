package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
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
// names, as "terraform 1.2.3", from install-cli inputs and matrix lists.
func cliVersionsInWorkflows(workflows map[string]string) []string {
	input := regexp.MustCompile(`(?m)^\s*(terraform|tofu)_version:\s*["']?([0-9]+\.[0-9]+\.[0-9]+)`)
	matrix := regexp.MustCompile(`(?m)^\s*(terraform|tofu):\s*\[([^\]]*)\]`)
	var found []string
	for _, text := range workflows {
		for _, m := range input.FindAllStringSubmatch(text, -1) {
			found = append(found, m[1]+" "+m[2])
		}
		for _, m := range matrix.FindAllStringSubmatch(text, -1) {
			for _, v := range strings.Split(m[2], ",") {
				found = append(found, m[1]+" "+strings.Trim(v, ` "'`))
			}
		}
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
		raw, err := os.ReadFile(f) //nolint:gosec // a workflow in this repository
		if err != nil {
			t.Fatal(err)
		}
		texts[f] = string(raw)
	}
	return texts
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
		"an install input":     {`tofu_version: "1\.13\.11"`, `tofu_version: "1.13.10"`, "tofu 1.13.10 has no lines"},
		"a single-job version": {`terraform_version: "1\.17\.2"`, `terraform_version: "1.17.3"`, "terraform 1.17.3 has no lines"},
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
// download or the cache, and nothing when it isn't.
func TestInstallCLIRefusesAnArchiveThatIsNotPinned(t *testing.T) {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	pin := readPins(t)["terraform 1.17.2"]
	if pin.sha256[platform] == "" {
		t.Skipf("no terraform 1.17.2 pin for %s", platform)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ci"), 0o750); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("terraform 1.17.2 %s %s\n", platform, pin.sha256[platform])
	if err := os.WriteFile(filepath.Join(root, pinnedDownloads), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	curl := `#!/bin/sh
[ "$1" = "-fsSL" ] && [ "$4" = "-o" ] && [ "$6" = "--" ] && [ "$7" = "$REPOAUDIT_WANT_URL" ] || exit 2
cat "$REPOAUDIT_ARCHIVE_FIXTURE" > "$5"
`
	if err := os.WriteFile(filepath.Join(tools, "curl"), []byte(curl), 0o700); err != nil { //nolint:gosec // the fake curl has to run
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REPOAUDIT_WANT_URL", pin.url(platform))
	cacheDir := t.TempDir()
	t.Setenv("TOOLS_BIN", cacheDir)
	fixture := filepath.Join(t.TempDir(), "archive.zip")
	t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", fixture)
	if err := os.WriteFile(fixture, zipWith(t, "terraform", "not the real terraform"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A binary an earlier run unpacked, and a cached archive that changed.
	if err := os.MkdirAll(filepath.Join(root, ".tools", "cli", "terraform-1.17.2"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".tools", "cli", "terraform-1.17.2", "terraform"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	sys := auditSystem{root: root, temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}
	code, err := sys.installCLI([]string{"terraform", "1.17.2"})
	if code == 0 || err == nil || !strings.Contains(err.Error(), "want "+pin.sha256[platform]) {
		t.Fatalf("a download that isn't the pinned archive was accepted: exit %d, %v", code, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".tools", "cli", "terraform-1.17.2")); !os.IsNotExist(err) {
		t.Fatalf("a refused archive left a binary behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, pin.filename(platform))); !os.IsNotExist(err) {
		t.Fatalf("a refused archive stayed in the cache, so the next run can't download it again: %v", err)
	}
	for _, args := range [][]string{{"terraform", "1.0.0"}, {"tofu", "1.17.2"}, {"vault", "1.17.2"}, {"terraform"}} {
		if code, err := sys.installCLI(args); code == 0 || err == nil {
			t.Errorf("install-cli %q was accepted", args)
		}
	}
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
	if err := unpackBinary(zipWith(t, "tofu", "fixture"), "tofu", dir); err != nil {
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
	if err := unpackBinary(zipWith(t, "terraform", "fixture"), "tofu", open()); err == nil {
		t.Fatal("an archive without tofu was accepted")
	}
}
