package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// docsRead is a docs or templates path a Go test names, and where.
type docsRead struct{ pkg, test, path string }

// docsReads finds the docs and templates paths Go tests name: a literal such
// as "../../docs/index.md", or the constant start of a filepath.Join. A path
// that isn't in the tree is a fixture. A directory stands for every file in it.
func docsReads(t *testing.T, repo string) []docsRead {
	t.Helper()
	// These tests walk the whole tree through helpers that take the root.
	reads := []docsRead{{"internal/repocheck", "", "docs"}, {"internal/repocheck", "", "templates"}}
	err := filepath.WalkDir(repo, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && file != repo && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata") {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(file, "_test.go") {
			return nil
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		pkg, err := filepath.Rel(repo, filepath.Dir(file))
		if err != nil {
			return err
		}
		for _, decl := range parsed.Decls {
			test := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				test = fn.Name.Name
			}
			for _, name := range namedDocs(decl) {
				if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(name))); err == nil {
					reads = append(reads, docsRead{filepath.ToSlash(pkg), test, name})
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return reads
}

func namedDocs(node ast.Node) []string {
	var names []string
	add := func(name string) {
		for strings.HasPrefix(name, "../") {
			name = strings.TrimPrefix(name, "../")
		}
		if strings.HasPrefix(name, "docs/") || strings.HasPrefix(name, "templates/") {
			names = append(names, path.Clean(name))
		}
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if text, ok := stringLiteral(n); ok {
			add(text)
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn, ok := call.Fun.(*ast.SelectorExpr); !ok || fn.Sel.Name != "Join" {
			return true
		}
		var parts []string
		for _, arg := range call.Args {
			text, ok := stringLiteral(arg)
			switch {
			case ok && (len(parts) > 0 || text == "docs" || text == "templates"):
				parts = append(parts, text)
			case !ok && len(parts) > 0:
				add(path.Join(parts...) + "/")
				return true
			}
		}
		add(path.Join(parts...) + "/")
		return true
	})
	return names
}

func stringLiteral(n ast.Node) (string, bool) {
	lit, ok := n.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(lit.Value)
	return text, err == nil
}

// jobsRunning is the CI jobs that run a package's tests: the job whose matrix
// names the package, or the one that takes the rest. Acceptance tests that
// need Terraform skip there and run in against-fake.
func jobsRunning(t *testing.T, repo string, read docsRead) string {
	t.Helper()
	if read.pkg == "internal/acceptance" && strings.HasPrefix(read.test, "TestAcc") {
		return "against-fake"
	}
	raw, err := os.ReadFile(filepath.Join(repo, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct{ Include []struct{ Package string } }
			}
		}
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{"test", "test-slow", "test-sdk"} {
		legs := workflow.Jobs[job].Strategy.Matrix.Include
		if len(legs) == 0 {
			t.Fatalf("ci.yml job %s lists no packages", job)
		}
		for _, leg := range legs {
			pattern := strings.TrimPrefix(leg.Package, "./")
			prefix, tree := strings.CutSuffix(pattern, "/...")
			if read.pkg == pattern || tree && (read.pkg == prefix || strings.HasPrefix(read.pkg, prefix+"/")) {
				return job
			}
		}
	}
	return "test"
}

func filesUnder(t *testing.T, repo, name string) []string {
	t.Helper()
	var files []string
	err := fs.WalkDir(os.DirFS(repo), name, func(file string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, file)
		}
		return err
	})
	if err != nil || len(files) == 0 {
		t.Fatalf("%s: %d files, %v", name, len(files), err)
	}
	return files
}

// A change under docs or templates has to run every Go test that reads it, or
// a pull request passes and main turns red after the merge.
func TestDocsChangesRunTheTestsThatReadThem(t *testing.T) {
	repo, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	reads := docsReads(t, repo)
	for _, known := range []docsRead{
		{"internal/repocheck", "TestWorkerPoolGuideMatchesApply", "docs/guides/worker-pool-metadata.md"},
		{"internal/acceptance", "TestEveryUnimportableSurfaceIsNamed", "docs/guides/import.md"},
		{"internal/acceptance", "TestReplacementRulesNameEveryDocumentedAttribute", "docs/resources"},
		{"internal/acceptance", "TestAccWalkthrough_PublicAPIRequests", "docs/guides/walkthrough-api.md"},
	} {
		if !slices.Contains(reads, known) {
			t.Errorf("the scan doesn't see %s read %s", known.test, known.path)
		}
	}
	missed := map[string]bool{}
	for _, read := range reads {
		job := jobsRunning(t, repo, read)
		for _, file := range filesUnder(t, repo, read.path) {
			if key := job + file; !selectPaths([]string{file}).Jobs[job] && !missed[key] {
				missed[key] = true
				t.Errorf("a change to %s skips %s, where %s %s reads it", file, job, read.pkg, read.test)
			}
		}
	}
}
