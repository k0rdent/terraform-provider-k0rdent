package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProviderCensusReportsVPCRefusalMovesOutsideItsInventory(t *testing.T) {
	t.Parallel()
	const module = "provider.test"
	const goMod = "module " + module + "\n\ngo 1.26\n"
	for _, tc := range []struct {
		name, directory, importPath, additionalMod string
		warned                                     bool
	}{
		{name: "regular package", directory: "internal/provider/vpcrefusal", importPath: module + "/internal/provider/vpcrefusal"},
		{name: "testdata package", directory: "internal/provider/testdata/vpcrefusal", importPath: module + "/internal/provider/testdata/vpcrefusal", warned: true},
		{
			name: "local module replacement", directory: "third_party/vpcrefusal", importPath: module + "/vpcrefusal", warned: true,
			additionalMod: "\nrequire " + module + "/vpcrefusal v0.0.0\nreplace " + module + "/vpcrefusal => ./third_party/vpcrefusal\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			file := tc.directory + "/vpcrefusal.go"
			writeGraphFixture(t, root, releaseManifest, graphFixtureRelease)
			writeGraphFixture(t, root, "go.mod", goMod+tc.additionalMod)
			if tc.additionalMod != "" {
				writeGraphFixture(t, root, tc.directory+"/go.mod", "module "+tc.importPath+"\n\ngo 1.26\n")
			}
			writeGraphFixture(t, root, file, refusalScopeFixture)
			writeGraphFixture(t, root, "internal/provider/teardown_read.go", `package provider
import "`+tc.importPath+`"
var localVPC = vpcrefusal.LocalMissing
var remoteVPC = vpcrefusal.RemoteMissing
`)
			writeGraphFixture(t, root, "docs/resources/vpc.md", "# VPC")
			result, err := measureRepository(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.warned {
				if result.ScopeWarning != "" {
					t.Fatalf("ordinary provider import: %s", result.ScopeWarning)
				}
				return
			}
			var baseline strings.Builder
			if err := writeSizeRows(&baseline, productSizes(result)); err != nil {
				t.Fatal(err)
			}
			writeGraphFixture(t, root, sizeBaseline, baseline.String())
			for _, ledger := range []string{sizeReasons, removedTests} {
				writeGraphFixture(t, root, ledger, "# empty fixture ledger\n")
			}
			var out strings.Builder
			if err := checkCodeSize(t.Context(), &out, root, sizeBaseline, "", result); err != nil {
				t.Fatal(err)
			}
			want := "warning: R4: head: provider imports Go source outside the code-size census: " + tc.importPath + " (" + file + ")"
			if !strings.Contains(out.String(), want) {
				t.Fatalf("scope report = %s, want %q", &out, want)
			}
			if err := writeCodeSize(root, sizeBaseline, result); err == nil {
				t.Fatal("the baseline writer accepted an incomplete census")
			}
		})
	}
}

func TestScopeReportLabelsExistingExclusions(t *testing.T) {
	t.Parallel()
	const (
		excluded = "internal/provider/testdata/outside/"
		pkg      = "provider.test/internal/provider/testdata/outside"
		provider = "internal/provider/provider.go"
		prefix   = "provider imports Go source outside the code-size census: "
	)
	root := t.TempDir()
	writeGraphFixture(t, root, releaseManifest, graphFixtureRelease)
	writeGraphFixture(t, root, "go.mod", "module provider.test\n\ngo 1.26\n")
	writeGraphFixture(t, root, "docs/resources/example.md", "# Example")
	writeGraphFixture(t, root, "internal/k0rdent/sdk_test.go", "package k0rdent\n")
	const importsOutside = "package provider\nimport _ \"" + pkg + "\"\n"
	writeGraphFixture(t, root, provider, importsOutside)
	for _, file := range []string{"a.go", "b.go"} {
		writeGraphFixture(t, root, excluded+file, "package outside\n")
	}
	var baseline strings.Builder
	if err := writeSizeRows(&baseline, sizes{}); err != nil {
		t.Fatal(err)
	}
	writeGraphFixture(t, root, sizeBaseline, baseline.String())
	for _, ledger := range []string{sizeReasons, removedTests} {
		writeGraphFixture(t, root, ledger, "# empty fixture ledger\n")
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	commit := func(message string) {
		t.Helper()
		git("add", "--", ".")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "core.hooksPath=/dev/null",
			"commit", "--no-gpg-sign", "--allow-empty", "-qm", message)
	}
	git("init", "-q")
	commit("test: record excluded provider imports")
	// The target branch adds c.go independently. Comparing against its tip
	// would mislabel the same addition on the PR as existing.
	writeGraphFixture(t, root, excluded+"c.go", "package outside\n")
	commit("test: add an exclusion on the target branch")
	git("branch", "target-tip")
	git("checkout", "-q", "--detach", "HEAD^")
	commit("test: diverge from the target branch")

	scopeDetails := func(files ...string) string {
		var entries []string
		for _, file := range files {
			entries = append(entries, pkg+" ("+excluded+file+")")
		}
		return prefix + strings.Join(entries, ", ")
	}
	for _, tc := range []struct {
		name, headLabel string
		headFiles       []string
	}{
		{name: "unchanged", headLabel: "existing on base", headFiles: []string{"a.go", "b.go"}},
		{name: "wider in same package", headLabel: "warning", headFiles: []string{"a.go", "b.go", "c.go"}},
		{name: "smaller", headLabel: "existing on base", headFiles: []string{"a.go"}},
		{name: "different with same count", headLabel: "warning", headFiles: []string{"a.go", "d.go"}},
		{name: "base only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, file := range []string{"a.go", "b.go", "c.go", "d.go"} {
				if slices.Contains(tc.headFiles, file) {
					writeGraphFixture(t, root, excluded+file, "package outside\n")
				} else if err := os.Remove(filepath.Join(root, excluded, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			source := importsOutside
			if len(tc.headFiles) == 0 {
				source = "package provider\n"
			}
			writeGraphFixture(t, root, provider, source)
			result, err := measureRepository(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := checkCodeSize(t.Context(), &out, root, sizeBaseline, "target-tip", result); err != nil {
				t.Fatal(err)
			}
			var scopeLines []string
			for line := range strings.SplitSeq(out.String(), "\n") {
				if strings.Contains(line, prefix) {
					scopeLines = append(scopeLines, line)
				}
			}
			var want []string
			if tc.headLabel != "" {
				want = append(want, tc.headLabel+": R4: head: "+scopeDetails(tc.headFiles...))
			}
			want = append(want, "existing on base: R4: base: "+scopeDetails("a.go", "b.go"))
			if !slices.Equal(scopeLines, want) {
				t.Errorf("scope findings:\n%s\nwant:\n%s", strings.Join(scopeLines, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

const refusalScopeFixture = `package vpcrefusal

import (
	"fmt"
	"net/http"
	"strings"
)

type Refusal struct { StatusCode int; Message string }

func LocalMissing(refusal *Refusal, id string) bool {
	return refusal.StatusCode == http.StatusNotFound && strings.Contains(refusal.Message, fmt.Sprintf("not found: vpc %q", id))
}

func RemoteMissing(refusal *Refusal, id string) bool {
	return refusal.StatusCode == http.StatusUnprocessableEntity &&
		strings.Contains(refusal.Message, fmt.Sprintf("remoteVpc %q not found", id))
}
`
