package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

var managedMethod = regexp.MustCompile(`^(Create|Delete|Update|Scale|Upgrade|Patch|Post|Rotate|SetVPC|Execute)(Cluster|Project|Network|Subnet|SecurityGroup|FileStore|Instance|VPC|Webhook)|^(SetVPCSecurityGroups|CancelCluster|SendCreate|CreateChecked|MintToken)`)

// Audit the guard against the generated HTTP contract, independently of
// which calls the provider currently makes. Include direct token calls here
// too. Authentication inside the transport does not need a resource permit.
func TestManagedWriteMethods(t *testing.T) {
	client := reflect.TypeFor[*sdk.Client]()
	for id, op := range k0rdent.Operations {
		if op.Method == "GET" || op.Method == "HEAD" {
			continue
		}
		name := strings.ToUpper(id[:1]) + id[1:]
		if _, ok := client.MethodByName(name); !ok {
			t.Errorf("%s has no matching SDK method %s", id, name)
		}
		t.Log(op.Method, name)
		if !managedMethod.MatchString(name) {
			t.Errorf("ownership guard misses %s", name)
		}
	}
	for _, name := range []string{"SendCreate", "CreateChecked", "MintTokenWithFormData"} {
		if !managedMethod.MatchString(name) {
			t.Errorf("ownership guard misses %s", name)
		}
	}
}

// Check selector references as well as calls, so assigning the method to a
// variable cannot sidestep the rule.
func TestManagedWritesRequireOwnershipGate(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "internal/provider/*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fs := token.NewFileSet()
	count := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fs, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		count += checkManagedWrites(t, fs, f)
	}
	if count < 30 {
		t.Fatalf("found only %d managed SDK writes", count)
	}
}

func checkManagedWrites(t *testing.T, fs *token.FileSet, f *ast.File) int {
	// Only managedDelete checks after the token wait, and only for a DELETE.
	allowed, deletes := map[*ast.SelectorExpr]bool{}, map[*ast.SelectorExpr]bool{}
	count := 0
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			name, ok := x.Fun.(*ast.Ident)
			if ok && len(x.Args) == 2 {
				switch name.Name {
				case "managedWrite", "managedExchange":
					markManagedReturn(x.Args[1], allowed)
				case "managedDelete":
					markManagedReturn(x.Args[1], deletes)
				}
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "k0rdent" {
				return true
			}
			if managedMethod.MatchString(x.Sel.Name) {
				count++
				gate := allowed
				if strings.HasPrefix(x.Sel.Name, "Delete") {
					gate = deletes
				}
				if !gate[x] {
					t.Errorf("%s calls %s outside the ownership gate", fs.Position(x.Pos()), x.Sel.Name)
				}
			}
		}
		return true
	})
	return count
}

func markManagedReturn(expr ast.Expr, allowed map[*ast.SelectorExpr]bool) {
	f, ok := expr.(*ast.FuncLit)
	if !ok {
		return
	}
	for _, s := range f.Body.List {
		ret, ok := s.(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			continue
		}
		call, ok := ret.Results[0].(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			continue
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		allowed[sel] = true
	}
}
