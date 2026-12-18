package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestPipelineAcceptanceTestsAreIndexed(t *testing.T) {
	root := repoRoot(t)
	tests := pipelineTestNames(t, filepath.Join(root, "internal", "acceptance"))
	doc, err := os.ReadFile(filepath.Join(root, "TESTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	index, err := testmatrix.PipelineTests(string(doc))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range tests {
		if !slices.Contains(index, name) {
			t.Errorf("TESTING.md's pipeline index is missing %s", name)
		}
	}
	for _, name := range index {
		if !slices.Contains(tests, name) {
			t.Errorf("TESTING.md's pipeline workflow names %s, which has no pipeline acceptance test", name)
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
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, testmatrix.PipelineTestPrefix) {
				continue
			}
			if !pipelineTestSignature(fn.Type, parsed.Imports) {
				t.Errorf("%s must take one *testing.T and return nothing", fn.Name.Name)
				continue
			}
			if fn.Body != nil && slices.ContainsFunc(fn.Body.List, callsFakeOnly) {
				t.Errorf("%s calls fakeOnly, but release pipeline tests must run against the real API", fn.Name.Name)
			}
			names = append(names, fn.Name.Name)
		}
	}
	slices.Sort(names)
	return names
}

func callsFakeOnly(stmt ast.Stmt) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := expr.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	name, ok := call.Fun.(*ast.Ident)
	return ok && name.Name == "fakeOnly"
}

func pipelineTestSignature(fn *ast.FuncType, imports []*ast.ImportSpec) bool {
	if fn.TypeParams != nil || fn.Params.NumFields() != 1 || fn.Results.NumFields() != 0 {
		return false
	}
	arg, ok := fn.Params.List[0].Type.(*ast.StarExpr)
	return ok && slices.ContainsFunc(imports, func(spec *ast.ImportSpec) bool {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != "testing" {
			return false
		}
		name := "testing"
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "." {
			value, ok := arg.X.(*ast.Ident)
			return ok && value.Name == "T"
		}
		value, ok := arg.X.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := value.X.(*ast.Ident)
		return ok && pkg.Name == name && value.Sel.Name == "T"
	})
}
