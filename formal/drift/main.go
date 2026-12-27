package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const lockFile = "formal/drift-lock.json"

const mappingFile = "formal/mapping.json"

var models = []string{"ClusterCreate", "ClusterDestroy", "PoolScale"}

type mapping struct {
	Model []string `json:"model"`
	Code  []string `json:"code"`
	Tests []string `json:"tests"`
}

func main() {
	write := flag.Bool("write", false, "record hashes after reviewing the model, Go source and tests")
	flag.Parse()
	if err := check(*write); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func check(write bool) error {
	anchors, err := collectAnchors()
	if err != nil {
		return err
	}
	hashes, err := fingerprints(anchors)
	if err != nil {
		return err
	}
	if write {
		data, err := json.MarshalIndent(hashes, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(lockFile, append(data, '\n'), 0o600)
	}
	var reviewed map[string]string
	if err := loadJSON(lockFile, &reviewed); err != nil {
		return err
	}
	var changed []string
	for file, digest := range hashes {
		if digest != reviewed[file] {
			changed = append(changed, file)
		}
		delete(reviewed, file)
	}
	for file := range reviewed {
		changed = append(changed, file)
	}
	if len(changed) != 0 {
		slices.Sort(changed)
		return fmt.Errorf("formal drift: review the model and mapped tests for these changes:\n  %s", strings.Join(changed, "\n  "))
	}
	fmt.Println("Lifecycle models, mapped Go declarations and tests match the reviewed fingerprints.")
	return nil
}

func collectAnchors() (map[string]bool, error) {
	anchors := make(map[string]bool)
	for _, model := range models {
		body, err := readRepoFile(modelFile(model))
		if err != nil {
			return nil, err
		}
		inventory, err := modelInventory(string(body))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", modelFile(model), err)
		}
		var rows []mapping
		if rows, err = mappingRows(model); err != nil {
			return nil, err
		}
		mapped, err := checkMapping(inventory, rows)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", mappingFile, model, err)
		}
		for anchor, test := range mapped {
			anchors[anchor] = anchors[anchor] || test
		}
	}
	return anchors, nil
}

func modelFile(model string) string { return "formal/" + model + ".tla" }

func mappingRows(model string) ([]mapping, error) {
	var all map[string][]mapping
	if err := loadJSON(mappingFile, &all); err != nil {
		return nil, err
	}
	rows, ok := all[model]
	if !ok {
		return nil, fmt.Errorf("%s has no mapping for %s", mappingFile, model)
	}
	return rows, nil
}

func loadJSON(path string, dest any) error {
	data, err := readRepoFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

var (
	variables = regexp.MustCompile(`(?m)^VARIABLES (.+)$`)
	phaseSet  = regexp.MustCompile(`(?s)\bphase \\in \{([^}]+)\}`)
	remoteSet = regexp.MustCompile(`(?s)\bstate : \{([^}]+)\}`)
	opHeader  = regexp.MustCompile(`(?m)^(\w+)(?:\([^\n]*\))? ==[ \t]*`)
	quoted    = regexp.MustCompile(`"([a-z-]+)"`)
	word      = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9]*\b`)
)

func modelInventory(model string) (map[string]bool, error) {
	op := opBodies(model)
	inventory := map[string]bool{"action.Init": true}
	for _, name := range []string{"ClientStep", "Next"} {
		if err := addActions(inventory, op, name); err != nil {
			return nil, err
		}
	}
	vars := variables.FindStringSubmatch(model)
	if vars == nil {
		return nil, errors.New("formal drift: missing variable declarations")
	}
	for field := range strings.SplitSeq(vars[1], ",") {
		inventory["field."+strings.TrimSpace(field)] = true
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

func checkMapping(inventory map[string]bool, rows []mapping) (map[string]bool, error) {
	anchors := make(map[string]bool)
	for _, row := range rows {
		if err := addRow(inventory, anchors, row); err != nil {
			return nil, err
		}
	}
	if len(inventory) != 0 {
		missing := slices.Sorted(maps.Keys(inventory))
		return nil, fmt.Errorf("formal drift: missing mapping for %s", strings.Join(missing, ", "))
	}
	return anchors, nil
}

func addRow(inventory, anchors map[string]bool, row mapping) error {
	if len(row.Model) == 0 || len(row.Code) == 0 || len(row.Tests) == 0 {
		return fmt.Errorf("formal drift: mapping needs model items, code and tests: %+v", row)
	}
	for _, name := range row.Model {
		if !inventory[name] {
			return fmt.Errorf("formal drift: extra or duplicate mapping %s", name)
		}
		delete(inventory, name)
	}
	for _, anchor := range row.Code {
		if _, exists := anchors[anchor]; !exists {
			anchors[anchor] = false
		}
	}
	for _, anchor := range row.Tests {
		anchors[anchor] = true
	}
	return nil
}

func fingerprints(anchors map[string]bool) (map[string]string, error) {
	hashes, err := fileHashes()
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	parsed := make(map[string]*ast.File)
	for anchor, test := range anchors {
		if hashes[anchor], err = anchorHash(fset, parsed, anchor, test); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

func fileHashes() (map[string]string, error) {
	files := []string{mappingFile, "formal/known-failures.txt", "formal/models_test.go", "formal/generate_test.go",
		"formal/drift/main.go", "formal/drift/main_test.go", "internal/provider/cluster_model_replay_internal_test.go",
		"internal/provider/cluster_destroy_replay_internal_test.go", "internal/provider/group_scale_replay_internal_test.go",
		"internal/provider/pool_replacement_model_internal_test.go"}
	for _, model := range models {
		files = append(files, modelFile(model))
	}
	configs, err := filepath.Glob("formal/*.cfg")
	if err != nil {
		return nil, err
	}
	hashes := make(map[string]string)
	for _, path := range append(files, configs...) {
		body, readErr := readRepoFile(path)
		if readErr != nil {
			return nil, readErr
		}
		hashes[path] = digest(body)
	}
	return hashes, nil
}

func anchorHash(fset *token.FileSet, parsed map[string]*ast.File, anchor string, test bool) (string, error) {
	file, name, ok := strings.Cut(anchor, "#")
	if !ok || test && (!strings.HasSuffix(file, "_test.go") || !strings.HasPrefix(name, "Test")) {
		return "", fmt.Errorf("formal drift: invalid source or test anchor %q", anchor)
	}
	if parsed[file] == nil {
		var err error
		if parsed[file], err = parser.ParseFile(fset, file, nil, parser.SkipObjectResolution); err != nil {
			return "", err
		}
	}
	node := findDeclaration(fset, parsed[file], name)
	if node == nil {
		return "", fmt.Errorf("formal drift: no declaration for %s", anchor)
	}
	var body bytes.Buffer
	if err := format.Node(&body, fset, node); err != nil {
		return "", fmt.Errorf("formatting %s: %w", anchor, err)
	}
	return digest(body.Bytes()), nil
}

func findDeclaration(fset *token.FileSet, file *ast.File, name string) ast.Node {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if functionName(fset, d) == name {
				return d
			}
		case *ast.GenDecl:
			if node := specDeclaration(d, name); node != nil {
				return node
			}
		}
	}
	return nil
}

func specDeclaration(d *ast.GenDecl, name string) ast.Node {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name.Name == name {
				return s
			}
		case *ast.ValueSpec:
			if slices.ContainsFunc(s.Names, func(id *ast.Ident) bool { return id.Name == name }) {
				return d
			}
		}
	}
	return nil
}

func functionName(fset *token.FileSet, decl *ast.FuncDecl) string {
	if decl.Recv == nil {
		return decl.Name.Name
	}
	var recv bytes.Buffer
	if err := format.Node(&recv, fset, decl.Recv.List[0].Type); err != nil {
		return ""
	}
	return strings.TrimPrefix(recv.String(), "*") + "." + decl.Name.Name
}

func digest(body []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func readRepoFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(path)
}
