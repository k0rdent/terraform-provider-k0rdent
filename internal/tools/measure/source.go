package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/uudashr/gocognit"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/golines"
)

const cognitiveLimit = 15

type sourceResults struct {
	lines                             map[string]int
	directives, cognitive, cyclomatic []string
	qlty                              [len(qltyMeasures)][]string
	readErr, parseErr                 error
}

func parseSources(tree fs.FS, owners map[string]string, thresholds qltyThresholds) sourceResults {
	result := sourceResults{lines: make(map[string]int)}
	fset := token.NewFileSet()
	packages := make(map[sourcePackage][]*ast.File)
	for _, name := range slices.Sorted(maps.Keys(owners)) {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		body, err := fs.ReadFile(tree, name)
		if err != nil {
			result.readErr = errors.Join(result.readErr, err)
			continue
		}
		result.lines[owners[name]] += golines.CountNonTest(name, body)
		file, err := parser.ParseFile(fset, name, body, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			result.parseErr = errors.Join(result.parseErr, fmt.Errorf("parse %s: %w", name, err))
			continue
		}
		for range suppressionLines(fset, file) {
			result.directives = append(result.directives, name)
		}
		if qltySource(name) {
			for measure, findings := range thresholds.scan(file, fset.File(file.Pos()), body) {
				for range findings {
					result.qlty[measure] = append(result.qlty[measure], name)
				}
			}
		}
		result.cyclomatic = append(result.cyclomatic, cyclomaticFindings(name, body, file)...)
		// Generated files are scored too: the generated client ships in the binary.
		key := sourcePackage{path.Dir(name), file.Name.Name, !nonTestGo(name)}
		packages[key] = append(packages[key], file)
	}
	result.cognitive = complexFunctions(fset, packages)
	return result
}

type sourcePackage struct {
	dir, name string
	test      bool
}

func suppressionLines(fset *token.FileSet, file *ast.File) map[int]bool {
	lines := make(map[int]bool)
	for _, group := range file.Comments {
		for _, c := range group.List {
			text := strings.TrimLeft(c.Text, "/ ")
			if rest, ok := strings.CutPrefix(text, "nolint"); ok && (rest == "" || strings.ContainsRune(": ", rune(rest[0]))) {
				lines[fset.PositionFor(c.Pos(), false).Line] = true
			}
		}
	}
	return lines
}

func complexFunctions(fset *token.FileSet, packages map[sourcePackage][]*ast.File) []string {
	var paths []string
	for _, files := range packages {
		for _, f := range files {
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok {
					// The scorer reads a function's doc comments to apply ignores.
					fn.Doc = nil
				}
			}
		}
		for _, stat := range gocognit.ComplexityStatsForFiles(files, fset, nil, nil) {
			if stat.Complexity > cognitiveLimit {
				paths = append(paths, stat.Pos.Filename)
			}
		}
	}
	slices.Sort(paths)
	return paths
}
