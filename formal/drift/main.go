package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

const mappingFile = "formal/mapping.json"

type mapping struct {
	Model []string `json:"model"`
	Code  []string `json:"code"`
	Tests []string `json:"tests"`
}

func main() {
	if err := check(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func check() error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()

	rowsByModel, err := loadMapping(root.FS())
	if err != nil {
		return err
	}
	models, err := modelFiles(root.FS())
	if err != nil {
		return err
	}
	index := make(map[string]map[string]bool)
	for _, file := range models {
		model := strings.TrimSuffix(strings.TrimPrefix(file, "formal/"), ".tla")
		rows := rowsByModel[model]
		if len(rows) == 0 {
			return fmt.Errorf("%s has no mapping for %s", mappingFile, file)
		}
		if err := checkModel(root.FS(), index, file, rows); err != nil {
			return err
		}
		delete(rowsByModel, model)
	}
	if len(rowsByModel) != 0 {
		return fmt.Errorf("%s references missing models: %s", mappingFile, strings.Join(slices.Sorted(maps.Keys(rowsByModel)), ", "))
	}
	return nil
}

func modelFiles(tree fs.FS) ([]string, error) {
	var files []string
	err := fs.WalkDir(tree, "formal", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && strings.HasSuffix(name, ".tla") {
			files = append(files, name)
		}
		return nil
	})
	return files, err
}

func checkModel(tree fs.FS, index map[string]map[string]bool, file string, rows []mapping) error {
	source, err := fs.ReadFile(tree, file)
	if err != nil {
		return err
	}
	inventory, err := modelInventory(string(source))
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if err := checkMapping(inventory, rows); err != nil {
		return fmt.Errorf("%s %s: %w", mappingFile, file, err)
	}
	for _, row := range rows {
		if err := checkRow(tree, index, row); err != nil {
			return fmt.Errorf("%s %s %v: %w", mappingFile, file, row.Model, err)
		}
	}
	return nil
}

var (
	variables    = regexp.MustCompile(`(?m)^[ \t]*VARIABLES?\s+([A-Za-z_][A-Za-z0-9_]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_]*)*)`)
	phaseSet     = regexp.MustCompile(`(?s)\bphase\s+\\in\s*\{([^}]+)\}`)
	remoteSet    = regexp.MustCompile(`(?s)\bstate\s*:\s*\{([^}]+)\}`)
	opHeader     = regexp.MustCompile(`(?m)^(\w+)(?:\([^\n]*\))? ==[ \t]*`)
	quoted       = regexp.MustCompile(`"([^"]*)"`)
	word         = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)
	modelComment = regexp.MustCompile(`(?s)\(\*.*?\*\)|\\\*[^\n]*`)
)

func modelInventory(model string) (map[string]bool, error) {
	model = modelComment.ReplaceAllString(model, " ")
	op := opBodies(model)
	inventory := make(map[string]bool)
	if _, ok := op["Init"]; ok {
		inventory["action.Init"] = true
	}
	for _, name := range []string{"ClientStep", "Next"} {
		if err := addActions(inventory, op, name); err != nil {
			return nil, err
		}
	}
	declarations := variables.FindAllStringSubmatch(model, -1)
	if len(declarations) == 0 {
		return nil, errors.New("formal drift: missing variable declarations")
	}
	for _, declaration := range declarations {
		for field := range strings.SplitSeq(declaration[1], ",") {
			inventory["field."+strings.TrimSpace(field)] = true
		}
	}
	for prefix, pattern := range map[string]*regexp.Regexp{"phase.": phaseSet, "remote.": remoteSet} {
		if err := addStates(inventory, op["TypeOK"], prefix, pattern); err != nil {
			return nil, err
		}
	}
	return inventory, nil
}

func opBodies(model string) map[string]string {
	op := make(map[string]string)
	headers := opHeader.FindAllStringSubmatchIndex(model, -1)
	for i, h := range headers {
		end := len(model)
		if i+1 < len(headers) {
			end = headers[i+1][0]
		}
		op[model[h[2]:h[3]]] = model[h[1]:end]
	}
	return op
}

func addActions(inventory map[string]bool, op map[string]string, name string) error {
	used := word.FindAllString(op[name], -1)
	if len(used) == 0 {
		return fmt.Errorf("formal drift: no actions found in %s", name)
	}
	for _, action := range used {
		if action == "ClientStep" {
			continue
		}
		if _, ok := op[action]; !ok {
			return fmt.Errorf("formal drift: %s refers to an unknown action %s", name, action)
		}
		inventory["action."+action] = true
	}
	return nil
}

func addStates(inventory map[string]bool, typeOK, prefix string, pattern *regexp.Regexp) error {
	set := pattern.FindStringSubmatch(typeOK)
	if set == nil {
		return fmt.Errorf("formal drift: missing TypeOK state set %s", prefix)
	}
	for _, value := range quoted.FindAllStringSubmatch(set[1], -1) {
		inventory[prefix+value[1]] = true
	}
	return nil
}

func checkMapping(inventory map[string]bool, rows []mapping) error {
	for _, row := range rows {
		for _, name := range row.Model {
			if !inventory[name] {
				return fmt.Errorf("extra or duplicate mapping %s", name)
			}
			delete(inventory, name)
		}
	}
	if len(inventory) != 0 {
		missing := slices.Sorted(maps.Keys(inventory))
		return fmt.Errorf("missing mapping for %s", strings.Join(missing, ", "))
	}
	return nil
}

func loadMapping(tree fs.FS) (map[string][]mapping, error) {
	data, err := fs.ReadFile(tree, mappingFile)
	if err != nil {
		return nil, err
	}
	var all map[string][]mapping
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", mappingFile, err)
	}
	return all, nil
}

func checkRow(tree fs.FS, index map[string]map[string]bool, row mapping) error {
	if len(row.Model) == 0 || len(row.Code) == 0 || len(row.Tests) == 0 {
		return fmt.Errorf("mapping needs model items, code and tests")
	}
	for _, anchor := range row.Code {
		if err := checkAnchor(tree, index, anchor, false); err != nil {
			return err
		}
	}
	for _, anchor := range row.Tests {
		if err := checkAnchor(tree, index, anchor, true); err != nil {
			return err
		}
	}
	return nil
}

func checkAnchor(tree fs.FS, index map[string]map[string]bool, anchor string, test bool) error {
	dir, name, ok := strings.Cut(anchor, "#")
	if !ok || !fs.ValidPath(dir) || name == "" {
		return fmt.Errorf("invalid mapping entry %q, want package directory#Function or package directory#Type.Method", anchor)
	}
	if index[dir] == nil {
		functions, err := packageFunctions(tree, dir)
		if err != nil {
			return fmt.Errorf("mapping entry %q: %w", anchor, err)
		}
		index[dir] = functions
	}
	if isTest, exists := index[dir][name]; !exists || test && !isTest {
		return fmt.Errorf("mapping entry %q has no matching declaration", anchor)
	}
	return nil
}

func packageFunctions(tree fs.FS, dir string) (map[string]bool, error) {
	entries, err := fs.ReadDir(tree, dir)
	if err != nil {
		return nil, err
	}
	functions := make(map[string]bool)
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		name := path.Join(dir, entry.Name())
		body, err := fs.ReadFile(tree, name)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, body, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				id := functionName(fn)
				isTest := strings.HasSuffix(name, "_test.go") && fn.Recv == nil && strings.HasPrefix(id, "Test")
				functions[id] = functions[id] || isTest
			}
		}
	}
	return functions, nil
}

func functionName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return fn.Name.Name
	}
	receiver := ast.Unparen(fn.Recv.List[0].Type)
	if pointer, ok := receiver.(*ast.StarExpr); ok {
		receiver = ast.Unparen(pointer.X)
	}
	switch expr := receiver.(type) {
	case *ast.IndexExpr:
		receiver = expr.X
	case *ast.IndexListExpr:
		receiver = expr.X
	}
	if name, ok := receiver.(*ast.Ident); ok {
		return name.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}
