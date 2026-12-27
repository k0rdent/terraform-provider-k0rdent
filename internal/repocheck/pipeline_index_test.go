package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestPipelineAcceptanceTestsAreIndexed(t *testing.T) {
	root := repoRoot(t)
	tests := pipelineTestNames(t, filepath.Join(root, "internal", "acceptance"))
	index := pipelineIndexNames(t, filepath.Join(root, "TESTING.md"))
	for _, name := range tests {
		if !slices.Contains(index, name) {
			t.Errorf("TESTING.md's pipeline index is missing %s", name)
		}
	}
	for _, name := range index {
		if !slices.Contains(tests, name) {
			t.Errorf("TESTING.md's pipeline index lists %s, which has no pipeline acceptance test", name)
		}
	}
}

func pipelineTestNames(t *testing.T, dir string) []string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var names []string
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, filepath.Join(dir, file.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "TestAccPipeline") {
				names = append(names, fn.Name.Name)
			}
		}
	}
	slices.Sort(names)
	return names
}

func pipelineIndexNames(t *testing.T, path string) []string {
	t.Helper()
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const heading = "### `make testacc-pipeline`"
	_, section, ok := strings.Cut(string(doc), "\n"+heading+"\n")
	if !ok {
		t.Fatalf("TESTING.md is missing %s", heading)
	}
	section, _, _ = strings.Cut(section, "\n#")
	row := regexp.MustCompile("^\\|[ \t]*`([[:alnum:]_]+)`[ \t]*\\|")
	var names []string
	for line := range strings.SplitSeq(section, "\n") {
		if match := row.FindStringSubmatch(line); match != nil {
			names = append(names, match[1])
		}
	}
	return names
}
