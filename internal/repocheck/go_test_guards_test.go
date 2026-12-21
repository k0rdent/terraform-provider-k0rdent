package repocheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

type goTestEvidence struct {
	sleeps, skips []string
}

func TestNoSleepsInGoTests(t *testing.T) {
	t.Parallel()
	var evidence goTestEvidence
	forGoTestSource(t, func(name string, set *token.FileSet, file *ast.File) {
		if strings.HasSuffix(name, "_test.go") {
			evidence.inspectTests(set, file)
		}
	})
	for _, site := range evidence.sleeps {
		t.Errorf("%s: direct time.Sleep in a Go test", site)
	}
}

func TestGoTestSkipsHaveReasons(t *testing.T) {
	t.Parallel()
	var evidence goTestEvidence
	forGoTestSource(t, func(name string, set *token.FileSet, file *ast.File) {
		if strings.HasSuffix(name, "_test.go") {
			evidence.inspectTests(set, file)
		}
	})
	for _, site := range evidence.skips {
		t.Errorf("%s: test skip needs a reason", site)
	}
}

func TestGoPackagesHaveTests(t *testing.T) {
	t.Parallel()
	unitTests, err := unitTestFiles(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	packages, tested := map[string]bool{}, map[string]bool{}
	forGoTestSource(t, func(name string, _ *token.FileSet, file *ast.File) {
		dir := path.Dir(name)
		if strings.HasSuffix(name, "_test.go") {
			tested[dir] = tested[dir] || unitTests[name] && hasTest(file)
		} else if hasExecutableCode(name, file) {
			packages[dir] = true
		}
	})
	for _, pkg := range slices.Sorted(maps.Keys(packages)) {
		if !tested[pkg] {
			t.Errorf("%s: package has no runnable Go test", pkg)
		}
	}
}

func forGoTestSource(t *testing.T, visit func(string, *token.FileSet, *ast.File)) {
	t.Helper()
	root := repoRoot(t)
	tree := os.DirFS(root)
	for name := range strings.SplitSeq(gitIn(t, root, "ls-files", "-z", "--", "*.go"), "\x00") {
		if name == "" || ignoredGoTestPath(name) {
			continue
		}
		body, err := fs.ReadFile(tree, name)
		if err != nil {
			t.Fatal(err)
		}
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, name, body, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(body[:set.PositionFor(file.Package, false).Offset], []byte("//go:build ignore\n")) {
			visit(name, set, file)
		}
	}
}

func ignoredGoTestPath(name string) bool {
	for part := range strings.SplitSeq(name, "/") {
		if part == "vendor" || part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			return true
		}
	}
	return false
}

func unitTestFiles(root string) (map[string]bool, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	// Match the build tags in make test-unit without requiring a race runtime to list files.
	cmd := exec.Command("go", "list", "-tags=testmatrix,race", "-json", "./...")
	if pinErr := execpath.Pin(cmd); pinErr != nil {
		return nil, pinErr
	}
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list default unit test files: %w", err)
	}
	selected := map[string]bool{}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg struct {
			Dir          string
			TestGoFiles  []string
			XTestGoFiles []string
		}
		decodeErr := decoder.Decode(&pkg)
		if decodeErr == io.EOF {
			break
		}
		if decodeErr != nil {
			return nil, fmt.Errorf("decode default unit test files: %w", decodeErr)
		}
		for _, name := range slices.Concat(pkg.TestGoFiles, pkg.XTestGoFiles) {
			rel, err := filepath.Rel(root, filepath.Join(pkg.Dir, name))
			if err != nil {
				return nil, err
			}
			selected[filepath.ToSlash(rel)] = true
		}
	}
	return selected, nil
}

func hasTest(file *ast.File) bool {
	testing := importedPackage(file, "testing")
	return slices.ContainsFunc(file.Decls, func(decl ast.Decl) bool {
		fn, ok := decl.(*ast.FuncDecl)
		return ok && runnableTest(fn, testing)
	})
}

func runnableTest(fn *ast.FuncDecl, testing string) bool {
	if fn.Recv != nil || fn.Body == nil || len(fn.Body.List) == 0 || fn.Name.Name == "TestMain" ||
		fn.Type.TypeParams.NumFields() != 0 || fn.Type.Params.NumFields() != 1 || fn.Type.Results.NumFields() != 0 {
		return false
	}
	arg, ok := ast.Unparen(fn.Type.Params.List[0].Type).(*ast.StarExpr)
	if !ok {
		return false
	}
	return testName(fn.Name.Name, "Test") && importedMember(arg.X, testing, "T") ||
		testName(fn.Name.Name, "Fuzz") && importedMember(arg.X, testing, "F")
}

func testName(name, prefix string) bool {
	suffix, found := strings.CutPrefix(name, prefix)
	first, _ := utf8.DecodeRuneInString(suffix)
	return found && !unicode.IsLower(first)
}

func hasExecutableCode(name string, file *ast.File) bool {
	base := path.Base(path.Dir(name))
	if ast.IsGenerated(file) || base == "mocks" || base == "fakes" {
		return false
	}
	return slices.ContainsFunc(file.Decls, func(decl ast.Decl) bool {
		fn, ok := decl.(*ast.FuncDecl)
		return ok && fn.Body != nil
	})
}

func (e *goTestEvidence) inspectTests(set *token.FileSet, file *ast.File) {
	clock := importedPackage(file, "time")
	loggedSkips := map[token.Pos]bool{}
	for node := range ast.Preorder(file) {
		switch x := node.(type) {
		case *ast.BlockStmt:
			recordLoggedSkips(x.List, loggedSkips)
		case *ast.CaseClause:
			recordLoggedSkips(x.Body, loggedSkips)
		case *ast.CommClause:
			recordLoggedSkips(x.Body, loggedSkips)
		case *ast.CallExpr:
			e.inspectCall(set, x, clock, loggedSkips[x.Pos()])
		}
	}
}

func (e *goTestEvidence) inspectCall(set *token.FileSet, call *ast.CallExpr, clock string, logged bool) {
	if importedMember(call.Fun, clock, "Sleep") {
		e.sleeps = append(e.sleeps, sourceLine(set, call.Pos()))
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	var missing bool
	switch sel.Sel.Name {
	case "Skip":
		missing = missingSkipReason(call.Args)
	case "Skipf":
		missing = missingSkipReason(call.Args[:min(1, len(call.Args))])
	case "SkipNow":
		missing = !logged
	default:
		return
	}
	if missing {
		e.skips = append(e.skips, sourceLine(set, call.Pos()))
	}
}

func recordLoggedSkips(statements []ast.Stmt, logged map[token.Pos]bool) {
	for i := 1; i < len(statements); i++ {
		skip, receiver, method := testCallStatement(statements[i])
		if receiver == nil || method != "SkipNow" {
			continue
		}
		log, caller, method := testCallStatement(statements[i-1])
		if caller != nil && receiver.Name == caller.Name && receiver.Obj == caller.Obj &&
			logHasReason(log.Args, method) {
			logged[skip.Pos()] = true
		}
	}
}

func logHasReason(args []ast.Expr, method string) bool {
	switch method {
	case "Log":
		return !missingSkipReason(args)
	case "Logf":
		return !missingSkipReason(args[:min(1, len(args))])
	default:
		return false
	}
}

func testCallStatement(stmt ast.Stmt) (*ast.CallExpr, *ast.Ident, string) {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return nil, nil, ""
	}
	call, ok := ast.Unparen(expr.X).(*ast.CallExpr)
	if !ok {
		return nil, nil, ""
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil, nil, ""
	}
	receiver, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok {
		return nil, nil, ""
	}
	return call, receiver, sel.Sel.Name
}

func importedMember(expr ast.Expr, pkg, member string) bool {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return pkg == "." && x.Name == member && x.Obj == nil
	case *ast.SelectorExpr:
		name, ok := ast.Unparen(x.X).(*ast.Ident)
		return ok && name.Obj == nil && name.Name == pkg && x.Sel.Name == member
	default:
		return false
	}
}

func importedPackage(file *ast.File, name string) string {
	for _, imp := range file.Imports {
		library, err := strconv.Unquote(imp.Path.Value)
		if err != nil || library != name {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return name
	}
	return ""
}

func missingSkipReason(args []ast.Expr) bool {
	for _, arg := range args {
		value, ok := ast.Unparen(arg).(*ast.BasicLit)
		if !ok || value.Kind != token.STRING {
			return false
		}
		text, err := strconv.Unquote(value.Value)
		if err != nil || strings.TrimSpace(text) != "" {
			return false
		}
	}
	return true
}

func sourceLine(set *token.FileSet, pos token.Pos) string {
	line := set.Position(pos)
	return fmt.Sprintf("%s:%d", line.Filename, line.Line)
}
