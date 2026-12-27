package main

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
)

func measureRepository(ctx context.Context, dir string) (report, error) {
	tree := os.DirFS(dir)
	result, err := measure(tree)
	if err != nil {
		return report{}, err
	}
	graph, err := analyzeProvider(ctx, dir, nil)
	if err != nil {
		return report{}, err
	}
	result.uncoveredImports = graph.uncoveredImports
	result.ScopeWarning = scopeWarning(result.uncoveredImports)
	return applyReachability(tree, result, graph.bodies)
}

func applyReachability(tree fs.FS, result report, reached map[string][]reachableBody) (report, error) {
	result.reached = reached
	result.UnitsPerLine = unitsPerLine
	result.Code, result.Comments = 0, 0
	result.ProviderLines, result.SDKClientLines, result.SDKFakeLines = 0, 0, 0
	result.RawCRUD, result.WeightedCRUD, result.WeightedCRUDPerResource = 0, 0, 0
	for i := range result.Files {
		file := &result.Files[i]
		bodies := reached[file.Path]
		// Traverse SDK bodies for reachability and review. Their lines are
		// already measured by the separate SDK product rows.
		if sdkLineScope(file.Path) != "" {
			bodies = nil
		}
		if err := applyFileReachability(tree, file, bodies); err != nil {
			return report{}, err
		}
		result.RawCRUD += file.RawCRUD
		result.WeightedCRUD += file.WeightedCRUD
		result.Code += file.Code
		result.Comments += file.Comments
		if providerSource(file.Path) {
			result.ProviderLines += file.Code
		}
		switch sdkLineScope(file.Path) {
		case sdkClient:
			result.SDKClientLines += file.Code
		case sdkFake:
			result.SDKFakeLines += file.Code
		}
	}
	if result.Managed > 0 {
		result.WeightedCRUDPerResource = result.WeightedCRUD / float64(result.Managed)
	}
	return result, nil
}

func applyFileReachability(tree fs.FS, file *sourceFile, bodies []reachableBody) error {
	raw, err := fs.ReadFile(tree, file.Path)
	if err != nil {
		return err
	}
	set := token.NewFileSet()
	syntax, err := parser.ParseFile(set, file.Path, raw, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	spans, err := measureSyntax(set, syntax, bodies)
	if err != nil {
		return fmt.Errorf("%s: %w", file.Path, err)
	}
	file.Code, file.RawCRUD, file.WeightedCRUD, file.Share = spans.code, spans.raw, spans.owners[resource], spans.owners
	file.Comments = spans.comments
	if spans.raw > 0 {
		for role := range file.Share {
			file.Share[role] /= float64(spans.raw)
		}
	}
	return nil
}
