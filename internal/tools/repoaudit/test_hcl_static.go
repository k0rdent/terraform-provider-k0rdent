package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
)

const staticGoDir = "static-go"

var (
	staticHCLFilePattern  = regexp.MustCompile(`(?m)^(.+\.go): [0-9]+ lines & [0-9]+/[0-9]+ blocks need formatting\.$`)
	staticHCLErrorLine    = regexp.MustCompile(`(?m)^time="[^"]+" level=error `)
	staticHCLParsePattern = regexp.MustCompile(`(?m)msg="block ([0-9]+) @ (.+\.go:[0-9]+) failed to process with: (failed to parse hcl: .+)"$`)
	staticHCLDiffPattern  = regexp.MustCompile(`(?m)^(.+\.go:[0-9]+)$`)
)

func (a auditSystem) staticHCL(args []string) (int, error) {
	tree := os.DirFS(a.root)
	files, err := scanFiles(tree, ".go")
	if err != nil {
		return 2, err
	}
	dir := filepath.Join(a.temp, staticGoDir)
	root, err := os.OpenRoot(a.temp)
	if err != nil {
		return 2, err
	}
	defer root.Close()
	if stageErr := stageStaticGo(tree, root, files); stageErr != nil {
		return 2, stageErr
	}
	a.root = dir
	command, err := a.goLinter(args, "terrafmt")
	if err != nil {
		return 2, err
	}
	// Terrafmt v1.0.1 uses bits 2 and 4 for parse and formatting findings.
	raw, err := scannerOutput(command.CombinedOutput, "terrafmt", 2, 4, 6)
	if err != nil {
		return 2, err
	}
	return a.checkStaticHCL(string(raw), files)
}

func stageStaticGo(tree fs.FS, root *os.Root, files []string) error {
	byDir := make(map[string][]string)
	for _, file := range files {
		dir := path.Dir(file)
		byDir[dir] = append(byDir[dir], file)
	}
	for _, dir := range slices.Sorted(maps.Keys(byDir)) {
		if err := stageStaticPackage(tree, root, dir, byDir[dir]); err != nil {
			return err
		}
	}
	return nil
}

type staticGoFile struct {
	name string
	body []byte
	file *ast.File
}

func stageStaticPackage(tree fs.FS, root *os.Root, dir string, files []string) error {
	set := token.NewFileSet()
	sources := make(map[string][]byte)
	packages := make(map[string]map[string]*ast.BasicLit)
	parsed := make([]staticGoFile, 0, len(files))
	for _, name := range files {
		body, err := fs.ReadFile(tree, name)
		if err != nil {
			return err
		}
		// Object resolution distinguishes local string constants from shadowing variables.
		file, err := parser.ParseFile(set, name, body, 0)
		if err != nil {
			return err
		}
		sources[name] = body
		parsed = append(parsed, staticGoFile{name, body, file})
		if packages[file.Name.Name] == nil {
			packages[file.Name.Name] = make(map[string]*ast.BasicLit)
		}
		for _, decl := range file.Decls {
			group, ok := decl.(*ast.GenDecl)
			if ok && group.Tok == token.CONST {
				recordFormatConstants(packages[file.Name.Name], group)
			}
		}
	}
	for _, source := range parsed {
		maskDynamicGoStrings(set, source, packages[source.file.Name.Name], sources)
	}
	if err := root.MkdirAll(path.Join(staticGoDir, dir), 0o700); err != nil {
		return err
	}
	for _, source := range parsed {
		if err := root.WriteFile(path.Join(staticGoDir, source.name), source.body, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func recordFormatConstants(constants map[string]*ast.BasicLit, group *ast.GenDecl) {
	for _, spec := range group.Specs {
		values, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range values.Names {
			literal := constString(values, i)
			if _, ambiguous := constants[name.Name]; ambiguous {
				literal = nil
			}
			constants[name.Name] = literal
		}
	}
}

func constString(values *ast.ValueSpec, i int) *ast.BasicLit {
	if i >= len(values.Values) {
		return nil
	}
	if literal, ok := ast.Unparen(values.Values[i]).(*ast.BasicLit); ok {
		return literal
	}
	return nil
}

var formatVerb = regexp.MustCompile(`%(?:\[[0-9]+\])?[-+# 0]*(?:[0-9]+|\*)?(?:\.(?:[0-9]+|\*))?(?:\[[0-9]+\])?[vTtbcdoOqxXUeEfFgGspw%]`)

// Preserve line offsets for terrafmt diagnostics while blanking dynamic literals.
func maskDynamicGoStrings(set *token.FileSet, source staticGoFile, constants map[string]*ast.BasicLit, sources map[string][]byte) {
	fmtName := fmtImportName(source.file)
	ast.Inspect(source.file, func(node ast.Node) bool {
		switch expr := node.(type) {
		case *ast.BinaryExpr:
			if expr.Op == token.ADD {
				maskConcatenation(set, source.body, expr.X)
				maskConcatenation(set, source.body, expr.Y)
			}
		case *ast.CallExpr:
			literal := goFormatLiteral(expr, fmtName, constants)
			if literal != nil && literal.Kind == token.STRING && formatVerb.MatchString(literal.Value) {
				maskLiteral(set, sources[set.PositionFor(literal.Pos(), false).Filename], literal)
			}
		}
		return true
	})
}

func fmtImportName(file *ast.File) string {
	for _, imp := range file.Imports {
		if name, err := strconv.Unquote(imp.Path.Value); err == nil && name == "fmt" {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return "fmt"
		}
	}
	return ""
}

func goFormatLiteral(call *ast.CallExpr, fmtName string, constants map[string]*ast.BasicLit) *ast.BasicLit {
	name := fmtFormatName(ast.Unparen(call.Fun), fmtName)
	index := 0
	switch name {
	case "Sprintf", "Printf", "Errorf":
	case "Fprintf", "Appendf":
		index = 1
	default:
		return nil
	}
	if index >= len(call.Args) {
		return nil
	}
	switch format := ast.Unparen(call.Args[index]).(type) {
	case *ast.BasicLit:
		return format
	case *ast.Ident:
		if format.Obj == nil {
			return constants[format.Name]
		}
		if values, ok := format.Obj.Decl.(*ast.ValueSpec); ok && format.Obj.Kind == ast.Con {
			for i, name := range values.Names {
				if name.Name == format.Name {
					return constString(values, i)
				}
			}
		}
	}
	return nil
}

func fmtFormatName(fun ast.Expr, fmtName string) string {
	switch target := fun.(type) {
	case *ast.SelectorExpr:
		pkg, ok := target.X.(*ast.Ident)
		if ok && pkg.Obj == nil && pkg.Name == fmtName {
			return target.Sel.Name
		}
	case *ast.Ident:
		if fmtName == "." && target.Obj == nil {
			return target.Name
		}
	}
	return ""
}

func maskConcatenation(set *token.FileSet, body []byte, operand ast.Expr) {
	if literal, ok := ast.Unparen(operand).(*ast.BasicLit); ok && literal.Kind == token.STRING {
		maskLiteral(set, body, literal)
	}
}

func maskLiteral(set *token.FileSet, body []byte, literal *ast.BasicLit) {
	start := set.PositionFor(literal.Pos(), false).Offset
	end := set.PositionFor(literal.End(), false).Offset
	for i := start + 1; i < end-1; i++ {
		if body[i] != '\n' {
			body[i] = ' '
		}
	}
}

func (a auditSystem) checkStaticHCL(raw string, files []string) (int, error) {
	filesSeen := map[string]bool{}
	for _, match := range staticHCLFilePattern.FindAllStringSubmatch(raw, -1) {
		filesSeen[match[1]] = true
	}
	covered := slices.Sorted(maps.Keys(filesSeen))
	if !slices.Equal(files, covered) {
		return 1, fmt.Errorf("terrafmt file census differs from disk: missing %v, unexpected %v",
			missingScanFiles(files, covered), missingScanFiles(covered, files))
	}
	parse := staticHCLParsePattern.FindAllStringSubmatch(raw, -1)
	if len(parse) != len(staticHCLErrorLine.FindAllString(raw, -1)) {
		return 2, errors.New("terrafmt reported an unrecognized error")
	}
	diffs := staticHCLDiffPattern.FindAllStringSubmatch(raw, -1)
	newFindings := len(diffs)
	for _, match := range diffs {
		fmt.Fprintf(a.stdout, "format: %s (1 new)\n", match[1])
	}
	for _, match := range parse {
		key := match[2] + " block " + match[1]
		fmt.Fprintf(a.stdout, "parse: %s\n", key)
		newFindings++
	}
	if newFindings != 0 {
		return 1, errors.New("review the new static HCL findings")
	}
	return 0, nil
}
