package repocheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Checks that hold a serviceability page to the files it describes. A page
// that names the contract the client is generated from goes stale when the
// client is regenerated against a different release.

// contractRelease is a k0rdent API release tag as a page names one.
var contractRelease = regexp.MustCompile(`\bv\d+\.\d+\.\d+-[a-z]+\.\d+\b|\bv1\.\d+\.\d+\b`)

// clientVersion is a client version a page names in prose, from when the
// client was a separate module pinned by version.
var clientVersion = regexp.MustCompile(`client version\W+(v\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?)\b`)

// clientCommit is a client commit a page names, from when the client was
// pinned by commit.
var clientCommit = regexp.MustCompile(`client commit\W+([0-9a-f]{40})\b`)

// clientContractIsNamed asserts that the page at doc names release, the
// contract the client in internal/k0rdent is generated from, and no other
// contract. No page under docs/ may name a client version or a client commit:
// the client is generated in this repository, so either is stale. A
// regenerate from a newer contract that leaves the prose on the old one fails
// here.
func clientContractIsNamed(root, doc, release string) error {
	page, err := os.ReadFile(filepath.Join(root, doc)) //nolint:gosec // a path inside this repository
	if err != nil {
		return fmt.Errorf("read %s: %w", doc, err)
	}
	if problems := proseMatchesTheContract(root, doc, string(page), release); len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// clientContract is the contract release internal/k0rdent/spec/SOURCE.json
// records the client's spec was cut from.
func clientContract(t *testing.T, root string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "internal", "k0rdent", "spec", "SOURCE.json")) //nolint:gosec // a path inside this repository
	if err != nil {
		t.Fatalf("read the client's source record: %v", err)
	}
	var src struct {
		Contract struct {
			ReleaseTag string `json:"releaseTag"`
		} `json:"contract"`
	}
	if err := json.Unmarshal(raw, &src); err != nil || src.Contract.ReleaseTag == "" {
		t.Fatalf("internal/k0rdent/spec/SOURCE.json has no contract release (%v)", err)
	}
	return src.Contract.ReleaseTag
}

// proseMatchesTheContract lists what in the docs disagrees with release.
func proseMatchesTheContract(root, doc, page, release string) []string {
	var problems []string
	if !strings.Contains(page, release) {
		problems = append(problems, fmt.Sprintf("%s doesn't name %s, the contract the client is generated from", doc, release))
	}
	for _, named := range contractRelease.FindAllString(page, -1) {
		if named != release {
			problems = append(problems, fmt.Sprintf("%s names contract %s, and the client is generated from %s",
				doc, named, release))
		}
	}
	pages, err := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	if err != nil {
		return append(problems, err.Error())
	}
	for _, path := range pages {
		raw, err := os.ReadFile(path) //nolint:gosec // a path inside this repository
		if err != nil {
			return append(problems, err.Error())
		}
		for _, m := range clientVersion.FindAllStringSubmatch(string(raw), -1) {
			problems = append(problems, fmt.Sprintf("docs/%s names client version %s, and the client is generated "+
				"in internal/k0rdent", filepath.Base(path), m[1]))
		}
		for _, m := range clientCommit.FindAllStringSubmatch(string(raw), -1) {
			problems = append(problems, fmt.Sprintf("docs/%s names client commit %s, and the client is generated "+
				"in internal/k0rdent", filepath.Base(path), m[1]))
		}
	}
	return problems
}

func TestTheClientContractIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"named", map[string]string{
			"docs/support-matrix.md": "the client in internal/k0rdent, generated from v1.3.0-dev.4",
		}, ""},
		{"a page naming an older contract", map[string]string{
			"docs/support-matrix.md": "v1.3.0-dev.4, then **v1.3.0-dev.3**",
		}, "docs/support-matrix.md names contract v1.3.0-dev.3, and the client is generated from v1.3.0-dev.4"},
		{"a page naming no contract", map[string]string{
			"docs/support-matrix.md": "the client",
		}, "docs/support-matrix.md doesn't name v1.3.0-dev.4"},
		{"another page still naming a client version", map[string]string{
			"docs/support-matrix.md":  "generated from v1.3.0-dev.4",
			"docs/release-signing.md": "builds against the client version\n`v0.1.0`, from",
		}, "docs/release-signing.md names client version v0.1.0"},
		{"a page still naming a client commit", map[string]string{
			"docs/support-matrix.md":  "generated from v1.3.0-dev.4",
			"docs/release-signing.md": "the pinned client commit `8bca31ed9bba55263b3e57b654ec7aa3f940fd00`",
		}, "docs/release-signing.md names client commit 8bca31ed9bba55263b3e57b654ec7aa3f940fd00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := clientContractIsNamed(writeTree(t, tc.files), "docs/support-matrix.md", "v1.3.0-dev.4")
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The real files.
func TestTheRepositorysClientIsDocumented(t *testing.T) {
	root := repoRoot(t)
	if err := clientContractIsNamed(root, "docs/support-matrix.md", clientContract(t, root)); err != nil {
		t.Error(err)
	}
}

func TestSDKReadmeQuickStart(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(filepath.Join(repoRoot(t), "internal", "k0rdent"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	readme, err := root.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, quickStart, _ := strings.Cut(string(readme), "\n## Quick start\n")
	quickStart, _, _ = strings.Cut(quickStart, "\n## ")
	_, link, _ := strings.Cut(quickStart, "[runnable example](")
	path, _, found := strings.Cut(link, ")")
	if !found {
		t.Fatal("the SDK README quick start must link to its runnable example")
	}
	source, err := root.ReadFile(path)
	if err != nil {
		t.Fatalf("read the SDK README's runnable example at %q: %v", path, err)
	}
	const declaration = "func Example_quickStart() {"
	_, body, found := strings.Cut(string(source), "\n"+declaration)
	if !found {
		t.Fatalf("%s has no Example_quickStart", path)
	}
	body, _, found = strings.Cut(body, "\n}\n")
	if !found {
		t.Fatalf("%s has an incomplete Example_quickStart", path)
	}
	_, snippet, _ := strings.Cut(quickStart, "\n```go\n")
	snippet, _, found = strings.Cut(snippet, "\n```")
	if !found || snippet != declaration+body+"\n}" {
		t.Fatalf("the SDK README quick-start snippet differs from %s", path)
	}
}
