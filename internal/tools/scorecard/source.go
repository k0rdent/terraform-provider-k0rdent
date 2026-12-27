package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type sourceEvidence struct {
	sleeps, skips, nolint, untested   []string
	gosec                             []gosecDirective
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
		if bytes.Contains(raw, []byte("#nosec")) || bytes.Contains(raw, []byte("gosec:disable")) {
			evidence.inspectGosec(set, file, name)
		}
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

type gosecSite struct {
	file, function, statement string
}

type gosecDirective struct {
	site        gosecSite
	line, rules string
}

const (
	repoAuditInstallPath = "internal/tools/repoaudit/install.go"
	repoAuditMainPath    = "internal/tools/repoaudit/main.go"
	checkedCommandRules  = "G204 G702"
)

// Pin the native gosec rules to statements so moving a line needs no budget change.
var gosecBudget = map[gosecSite]string{
	{"internal/tools/cipaths/main.go", "changedPaths", `cmd := exec.CommandContext(ctx, "git", "diff", "--name-only", "--no-renames", "-z", "--end-of-options", base, head, "--")`}:                                                                                                       "G204",
	{"internal/fakeserver/fakeserver.go", "owner", `cmd := exec.Command("curl", "--disable", "--noproxy", "*", "-sS", "-X", method, "-A", apiaudit.HarnessUserAgent, "-o", "/dev/null", "-w", "%{http_code}", "--connect-timeout", "1", "--max-time", "2", "-H", "@-", "--url", rawURL)`}: "G204",
	{"internal/tools/release/signingkey/signingkey.go", "(*signingCheck).gpg", `cmd := exec.Command("gpg", append([]string{"--batch"}, args...)...)`}:                                                                                                                                     "G204",
	{repoAuditInstallPath, "(auditSystem).buildGoTool", `build := exec.Command("go", "-C", filepath.Join("ci", tool), "build", "-mod=readonly", "-trimpath", "-o", binary, pkg)`}:                                                                                                         checkedCommandRules,
	{repoAuditInstallPath, "(auditSystem).buildZizmor", `unpack := exec.Command("tar", "-xzf", "-", "-C", a.temp, "--strip-components=1")`}:                                                                                                                                               "G204",
	{repoAuditInstallPath, "zizmorCargoCommand", `build := exec.Command("cargo", "install", "--locked", "--no-track", "--bin", "zizmor", "--path", ".", "--root", buildDir)`}:                                                                                                             checkedCommandRules,
	{repoAuditInstallPath, "(auditSystem).openCache", "if err := os.MkdirAll(override, 0o750); err != nil {\n\treturn nil, err\n}"}:                                                                                                                                                       "G703",
	{repoAuditInstallPath, "(auditSystem).verifiedArchive", `download := exec.Command("curl", "-fsSL", "--retry", "3", "-o", dst, "--", pin.url)`}:                                                                                                                                        "G204",
	{repoAuditMainPath, "(auditSystem).secretArgs", `copyIndex := exec.Command("git", "checkout-index", "--all", "--prefix="+tree+string(os.PathSeparator))`}:                                                                                                                             "G204",
	{repoAuditMainPath, "(auditSystem).resolveCommit", `cmd := exec.Command("git", "rev-parse", "--verify", "--end-of-options", revision+"^{commit}")`}:                                                                                                                                   checkedCommandRules,
	{repoAuditMainPath, "(auditSystem).runAudit", `return a.command(exec.Command(binary, args...))`}:                                                                                                                                                                                      checkedCommandRules,
	{
		file:      "internal/provider/create_converge.go",
		statement: "const createTokenRetryAdvice = \"A retry recovers an interrupted create without an import only when `create_token` was set before the first apply.\"",
	}: "G101",
}

var gosecComment = regexp.MustCompile(`^//[ \t]*#nosec[ \t]+(G[0-9]{3}(?:[ \t]+G[0-9]{3})*)[ \t]+--[ \t]+\S.*$`)

func (e *sourceEvidence) inspectGosec(set *token.FileSet, file *ast.File, name string) {
	for target, groups := range ast.NewCommentMap(set, file, file.Comments) {
		for _, group := range groups {
			for _, comment := range group.List {
				text := comment.Text
				if strings.Contains(text, "#nosec") || strings.Contains(text, "gosec:disable") {
					line := fmt.Sprintf("%s:%d", name, set.PositionFor(comment.Pos(), false).Line)
					site := gosecTarget(file, name, target, comment)
					e.gosec = append(e.gosec, gosecDirective{site: site, line: line, rules: gosecRules(text)})
				}
			}
		}
	}
}

func gosecRules(text string) string {
	match := gosecComment.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return ""
	}
	rules := strings.Fields(match[1])
	slices.Sort(rules)
	return strings.Join(rules, " ")
}

func gosecTarget(file *ast.File, name string, target ast.Node, comment *ast.Comment) gosecSite {
	if declaration := gosecPackageConstant(file, comment); declaration != "" {
		return gosecSite{file: name, statement: declaration}
	}
	statement, ok := target.(ast.Stmt)
	if !ok {
		return gosecSite{file: name}
	}
	text := canonicalGoNode(statement)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if fn.Body.Pos() <= target.Pos() && target.End() <= fn.Body.End() && uniqueStatement(fn, text) {
			return gosecSite{file: name, function: gosecFunction(fn), statement: text}
		}
	}
	return gosecSite{file: name}
}

func gosecPackageConstant(file *ast.File, comment *ast.Comment) string {
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST || group.Lparen.IsValid() || len(group.Specs) != 1 {
			continue
		}
		spec, ok := group.Specs[0].(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Comment == nil || !slices.Contains(spec.Comment.List, comment) {
			continue
		}
		value := &ast.ValueSpec{Names: spec.Names, Type: spec.Type, Values: spec.Values}
		return canonicalGoNode(&ast.GenDecl{Tok: token.CONST, Specs: []ast.Spec{value}})
	}
	return ""
}

func gosecFunction(fn *ast.FuncDecl) string {
	if fn.Recv.NumFields() == 0 {
		return fn.Name.Name
	}
	return "(" + canonicalGoNode(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func canonicalGoNode(node ast.Node) string {
	var out strings.Builder
	if err := format.Node(&out, token.NewFileSet(), node); err != nil {
		return ""
	}
	return out.String()
}

func uniqueStatement(fn *ast.FuncDecl, text string) bool {
	count := 0
	for node := range ast.Preorder(fn.Body) {
		if stmt, ok := node.(ast.Stmt); ok && canonicalGoNode(stmt) == text {
			count++
		}
	}
	return count == 1
}

func checkGosecBudget(directives []gosecDirective, budget map[gosecSite]string) (int, []string) {
	seen := map[gosecSite]bool{}
	ruleCount := 0
	var failures []string
	for _, d := range directives {
		want, approved := budget[d.site]
		switch {
		case d.rules == "":
			failures = append(failures, d.line+" use // #nosec G<rule> -- <reason> with explicit rule IDs")
		case !approved:
			failures = append(failures, d.line+" gosec suppression has no approved statement in the budget")
		case d.rules != want:
			failures = append(failures, fmt.Sprintf("%s gosec rules %q differ from the approved %q", d.line, d.rules, want))
		case seen[d.site]:
			failures = append(failures, d.line+" duplicates an approved gosec suppression")
		default:
			seen[d.site] = true
			ruleCount += len(strings.Fields(d.rules))
		}
	}
	for site, rules := range budget {
		if !seen[site] {
			failures = append(failures, fmt.Sprintf("%s %s is missing its approved gosec exception for %s", site.file, site.function, rules))
		}
	}
	slices.Sort(failures)
	return ruleCount, failures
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
