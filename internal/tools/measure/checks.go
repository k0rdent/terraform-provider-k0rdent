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
	"os/exec"
	"path"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/golines"
)

const providerFileLimit = 500

func trackedGoFiles(dir string) ([]string, error) {
	raw, err := gitOutput(dir, exec.Command("git", "ls-files", "-z", "--cached", "--", "*.go"))
	if err != nil {
		return nil, err
	}
	return slices.Collect(nulPaths(raw)), nil
}

func checkProviderFiles(tree fs.FS, packages map[string][]string) error {
	var findings []error
	for _, dir := range slices.Sorted(maps.Keys(packages)) {
		if dir == "internal/k0rdent" || strings.HasPrefix(dir, "internal/k0rdent/") {
			continue
		}
		for _, file := range slices.Sorted(slices.Values(packages[dir])) {
			name := path.Join(dir, file)
			if !cyclomaticSource(name, nil) {
				continue
			}
			body, err := fs.ReadFile(tree, name)
			if err != nil {
				return err
			}
			if lines := golines.CountNonTest(name, body); !sonarGenerated.Match(body) && lines > providerFileLimit {
				findings = append(findings, fmt.Errorf("%s: %d code lines, limit %d", name, lines, providerFileLimit))
			}
		}
	}
	return errors.Join(findings...)
}

func checkComplexity(tree fs.FS, files []string, base string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	// An empty or mistyped base must not be treated as a new repository.
	if _, err := root.Stat("go.mod"); err != nil {
		return fmt.Errorf("complexity base %s: %w", base, err)
	}
	current := make(map[string][]complexFunction)
	for _, name := range files {
		if !cyclomaticSource(name, nil) {
			continue
		}
		functions, err := overLimitFunctions(tree, name)
		if err != nil {
			return err
		}
		if len(functions) != 0 {
			dir := path.Dir(name)
			current[dir] = append(current[dir], functions...)
		}
	}
	var findings []error
	for _, dir := range slices.Sorted(maps.Keys(current)) {
		previous, err := baseComplexity(root.FS(), dir)
		if err != nil {
			return fmt.Errorf("base: %w", err)
		}
		findings = append(findings, comparePackageComplexity(current[dir], previous)...)
	}
	return errors.Join(findings...)
}

func baseComplexity(base fs.FS, dir string) ([]complexFunction, error) {
	entries, err := fs.ReadDir(base, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var functions []complexFunction
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		if !entry.Type().IsRegular() || !cyclomaticSource(name, nil) {
			continue
		}
		found, err := overLimitFunctions(base, name)
		if err != nil {
			return nil, err
		}
		functions = append(functions, found...)
	}
	return functions, nil
}

func comparePackageComplexity(current, previous []complexFunction) []error {
	if len(current) <= len(previous) {
		return nil
	}
	approved := make(map[string]int)
	for _, fn := range previous {
		approved[fn.name]++
	}
	var unmatched []complexFunction
	for _, fn := range current {
		if approved[fn.name] > 0 {
			approved[fn.name]--
		} else {
			unmatched = append(unmatched, fn)
		}
	}
	// Allow unmatched base functions to account for renames within the package.
	var findings []error
	for _, fn := range unmatched[len(unmatched)-(len(current)-len(previous)):] {
		findings = append(findings, fmt.Errorf("%s:%d: %s has cyclomatic complexity %d, limit %d", fn.file, fn.line, fn.name, fn.score, cyclomaticLimit))
	}
	return findings
}

type complexFunction struct {
	file, name  string
	line, score int
}

func overLimitFunctions(tree fs.FS, name string) ([]complexFunction, error) {
	body, err := fs.ReadFile(tree, name)
	if err != nil || !cyclomaticSource(name, body) {
		return nil, err
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, body, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var findings []complexFunction
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			if score := cyclomaticComplexity(fn); score > cyclomaticLimit {
				findings = append(findings, complexFunction{name, functionIdentity(fn), set.PositionFor(fn.Pos(), false).Line, score})
			}
		}
	}
	return findings, nil
}

func functionIdentity(fn *ast.FuncDecl) string {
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
