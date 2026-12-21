package repocheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
)

var hclFixtureStart = regexp.MustCompile(`(?s)^\s*(?:(?:#|//)[^\n]*\n\s*|/\*.*?\*/\s*)*(?:(?:resource|data|list|ephemeral|action|provider|module|variable|output|check)\s+"[^"]+"|(?:locals|terraform|import|moved|removed))`)

func TestComposedHCLFixturesAreFormatted(t *testing.T) {
	t.Parallel()
	tree := os.DirFS(repoRoot(t))
	err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && filepath.Ext(name) == ".go" {
			return checkComposedHCL(t, tree, name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func checkComposedHCL(t *testing.T, tree fs.FS, name string) error {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return err
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, raw, 0)
	if err != nil {
		return err
	}
	formatter := fmtImportName(file)
	ast.Inspect(file, func(node ast.Node) bool {
		value, composed := composedHCL(node, formatter)
		if !composed {
			return true
		}
		if !hclFixtureStart.MatchString(value) || !strings.Contains(value, "{") {
			return false
		}
		detail := composedHCLProblem(value)
		if detail != "" {
			t.Errorf("%s: composed Terraform fixture %s", set.Position(node.Pos()), detail)
		}
		return false
	})
	return nil
}

func composedHCLProblem(value string) string {
	raw := []byte(strings.TrimSpace(value) + "\n")
	if _, diags := hclsyntax.ParseConfig(raw, "fixture.tf", hcl.InitialPos); diags.HasErrors() {
		return "does not parse: " + diags.Error()
	}
	if formatted := string(hclwrite.Format(raw)); formatted != string(raw) {
		return "needs formatting"
	}
	return ""
}

func fmtImportName(file *ast.File) string {
	for _, spec := range file.Imports {
		if spec.Path.Value == `"fmt"` {
			if spec.Name != nil {
				return spec.Name.Name
			}
			return "fmt"
		}
	}
	return ""
}

// The second result identifies a composed expression even when it needs
// runtime values. Its subexpressions may contain incomplete HCL.
func composedHCL(node ast.Node, formatter string) (string, bool) {
	switch expr := node.(type) {
	case *ast.BinaryExpr:
		if expr.Op == token.ADD {
			value, _ := constantString(expr, 0)
			return value, true
		}
	case *ast.CallExpr:
		if fmtSprintf(expr.Fun, formatter) && len(expr.Args) > 0 {
			return renderFixtureFormat(expr.Args), true
		}
	}
	return "", false
}

func fmtSprintf(fun ast.Expr, formatter string) bool {
	switch expr := fun.(type) {
	case *ast.SelectorExpr:
		pkg, ok := expr.X.(*ast.Ident)
		return ok && pkg.Name == formatter && expr.Sel.Name == "Sprintf"
	case *ast.Ident:
		return formatter == "." && expr.Name == "Sprintf"
	}
	return false
}

func renderFixtureFormat(args []ast.Expr) string {
	pattern, ok := constantString(args[0], 0)
	if !ok {
		return ""
	}
	values := make([]any, 0, len(args)-1)
	for _, arg := range args[1:] {
		value, ok := constantString(arg, 0)
		if !ok {
			return ""
		}
		values = append(values, value)
	}
	return fmt.Sprintf(pattern, values...)
}

func constantString(expr ast.Expr, depth int) (string, bool) {
	if depth >= 64 {
		return "", false
	}
	switch expr := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		if expr.Kind == token.STRING {
			value, err := strconv.Unquote(expr.Value)
			return value, err == nil
		}
	case *ast.BinaryExpr:
		if expr.Op == token.ADD {
			left, leftOK := constantString(expr.X, depth+1)
			right, rightOK := constantString(expr.Y, depth+1)
			if leftOK && rightOK {
				return left + right, true
			}
		}
	case *ast.Ident:
		return constantBinding(expr, depth+1)
	}
	return "", false
}

func constantBinding(expr *ast.Ident, depth int) (string, bool) {
	if expr.Obj == nil || expr.Obj.Kind != ast.Con {
		return "", false
	}
	spec, ok := expr.Obj.Decl.(*ast.ValueSpec)
	if !ok {
		return "", false
	}
	for i, name := range spec.Names {
		if name.Name == expr.Obj.Name && i < len(spec.Values) {
			return constantString(spec.Values[i], depth)
		}
	}
	return "", false
}
