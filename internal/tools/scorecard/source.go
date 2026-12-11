package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type sourceEvidence struct {
	sleeps, skips, nolint, untested   []string
	packages, suppressions, skipSites int
}

func inspectSource(tree fs.FS, paths []string) (sourceEvidence, error) {
	var evidence sourceEvidence
	packages := map[string]bool{}
	tested := map[string]bool{}
	for _, name := range paths {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		set := token.NewFileSet()
		raw, err := fs.ReadFile(tree, name)
		if err != nil {
			return sourceEvidence{}, err
		}
		file, err := parser.ParseFile(set, name, raw, parser.ParseComments)
		if err != nil {
			return sourceEvidence{}, err
		}
		evidence.inspectSuppressions(set, file)
		switch {
		case ignoredTestSource(name, file):
			continue
		case strings.HasSuffix(name, "_test.go"):
			tested[path.Dir(name)] = tested[path.Dir(name)] || hasTest(file)
			evidence.inspectTests(set, file)
		case hasExecutableCode(name, file):
			packages[path.Dir(name)] = true
		}
	}
	for pkg := range packages {
		if !tested[pkg] {
			evidence.untested = append(evidence.untested, pkg)
		}
	}
	evidence.packages = len(packages)
	return evidence, nil
}

func hasTest(file *ast.File) bool {
	testing := importedPackage(file, "testing")
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && runnableTest(fn, testing) {
			return true
		}
	}
	return false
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
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			return true
		}
	}
	return false
}

func ignoredTestSource(name string, file *ast.File) bool {
	for part := range strings.SplitSeq(name, "/") {
		if part == "vendor" || part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			return true
		}
	}
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}
		for _, comment := range group.List {
			if strings.TrimSpace(comment.Text) == "//go:build ignore" {
				return true
			}
		}
	}
	return false
}

func (e *sourceEvidence) inspectSuppressions(set *token.FileSet, file *ast.File) {
	for _, group := range file.Comments {
		for _, comment := range group.List {
			isSuppression, reason := suppressionReason(comment.Text)
			if !isSuppression {
				continue
			}
			e.suppressions++
			if reason == "" {
				e.nolint = append(e.nolint, sourceLine(set, comment.Pos()))
			}
		}
	}
}

func suppressionReason(text string) (bool, string) {
	text, line := strings.CutPrefix(text, "//")
	body, directive := strings.CutPrefix(strings.TrimSpace(text), "nolint")
	if !line || !directive || (body != "" && !strings.ContainsAny(body[:1], ": \t")) {
		return false, ""
	}
	_, reason, _ := strings.Cut(body, "//")
	return true, strings.TrimSpace(reason)
}

func (e *sourceEvidence) inspectTests(set *token.FileSet, file *ast.File) {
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

func (e *sourceEvidence) inspectCall(set *token.FileSet, call *ast.CallExpr, clock string, logged bool) {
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
	e.skipSites++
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
	if expr, ok := stmt.(*ast.ExprStmt); ok {
		if call, ok := ast.Unparen(expr.X).(*ast.CallExpr); ok {
			if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
				if receiver, ok := ast.Unparen(sel.X).(*ast.Ident); ok {
					return call, receiver, sel.Sel.Name
				}
			}
		}
	}
	return nil, nil, ""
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
