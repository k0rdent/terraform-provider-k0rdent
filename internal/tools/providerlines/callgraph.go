package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

type reachableBody struct {
	start, end int
	owners     shares
}

const nonCRUD = len(shares{})

// providerReachability analyzes the provider and its same-module imports in
// each release build context.
// External dependencies provide types. Function and interface value references
// account for callbacks handed to code outside the module.
func providerReachability(ctx context.Context, dir string) (map[string][]reachableBody, error) {
	return providerReachabilityOverlay(ctx, dir, nil)
}

func providerReachabilityOverlay(ctx context.Context, dir string, overlay map[string][]byte) (map[string][]reachableBody, error) {
	graph, err := analyzeProvider(ctx, dir, overlay)
	return graph.bodies, err
}

type providerGraph struct {
	bodies           map[string][]reachableBody
	uncoveredImports []string
}

func analyzeProvider(ctx context.Context, dir string, overlay map[string][]byte) (providerGraph, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return providerGraph{}, err
	}
	targets, err := providerReleaseTargets(dir)
	if err != nil {
		return providerGraph{}, err
	}
	coverage := make(releaseCoverage)
	var uncovered []string
	for _, target := range targets {
		skipped, err := measureProviderTarget(ctx, dir, overlay, target, coverage)
		if err != nil {
			return providerGraph{}, fmt.Errorf("provider graph for %s/%s: %w", target.OS, target.Arch, err)
		}
		uncovered = append(uncovered, skipped...)
	}
	slices.Sort(uncovered)
	return providerGraph{bodies: coverage.bodiesByFile(), uncoveredImports: slices.Compact(uncovered)}, nil
}

func measureProviderTarget(ctx context.Context, dir string, overlay map[string][]byte, target releaseTarget, coverage releaseCoverage) ([]string, error) {
	pkgs, skipped, err := loadProviderModule(ctx, dir, overlay, target)
	if err != nil {
		return nil, err
	}
	program, _ := ssautil.Packages(pkgs, ssa.InstantiateGenerics)
	program.Build()
	roots := providerRoots(program, pkgs)
	edges := providerEdges(program, roots, pkgs)
	coverage.addTarget(dir, roots, edges)
	return skipped, nil
}

func loadProviderModule(ctx context.Context, dir string, overlay map[string][]byte, target releaseTarget) ([]*packages.Package, []string, error) {
	// Discover the local import closure before asking for syntax. Loading all
	// dependency syntax would also build SSA for the standard library and
	// third-party modules that are outside this census.
	cfg := &packages.Config{Context: ctx, Dir: dir, Overlay: overlay, Env: target.environment(), BuildFlags: target.flags,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedDeps | packages.NeedModule}
	provider, err := packages.Load(cfg, "./internal/provider/...")
	if err != nil {
		return nil, nil, fmt.Errorf("discover provider imports: %w", err)
	}
	if packageErr := checkProviderPackages(provider); packageErr != nil {
		return nil, nil, packageErr
	}
	skipped, err := uncoveredProviderImports(dir, provider)
	if err != nil {
		return nil, nil, err
	}
	paths, err := sameModuleImports(provider)
	if err != nil {
		return nil, nil, err
	}
	cfg.Mode = packages.LoadSyntax
	pkgs, err := packages.Load(cfg, paths...)
	if err != nil {
		return nil, nil, fmt.Errorf("load provider module packages: %w", err)
	}
	return pkgs, skipped, checkProviderPackages(pkgs)
}

func sameModuleImports(provider []*packages.Package) ([]string, error) {
	module := provider[0].Module
	if module == nil {
		return nil, errors.New("provider packages must be in a Go module")
	}
	var paths []string
	packages.Visit(provider, func(pkg *packages.Package) bool {
		if pkg.Module != nil && pkg.Module.Path == module.Path {
			paths = append(paths, pkg.PkgPath)
		}
		return true
	}, nil)
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func checkProviderPackages(pkgs []*packages.Package) error {
	if len(pkgs) == 0 {
		return errors.New("no provider packages found")
	}
	var problems []error
	packages.Visit(pkgs, func(pkg *packages.Package) bool {
		for _, problem := range pkg.Errors {
			problems = append(problems, problem)
		}
		return true
	}, nil)
	return errors.Join(problems...)
}

type providerCallEdges map[*ssa.Function][]*ssa.Function

type providerGraphs struct {
	precise, withFallback providerCallEdges
}

func providerEdges(program *ssa.Program, roots map[*ssa.Function]int, pkgs []*packages.Package) providerGraphs {
	// CHA covers possible interface implementations. VTA narrows dynamic
	// calls using the values that flow to each call site.
	conservative := cha.CallGraph(program)
	functions := analysisFunctions(conservative, roots)
	precise := vta.CallGraph(functions, nil)
	boundary := newLibraryBoundary(pkgs, functions)
	edges := providerGraphs{make(providerCallEdges, len(functions)), make(providerCallEdges, len(functions))}
	for fn := range functions {
		known, fallback := dispatchTargets(conservative.Nodes[fn], precise.Nodes[fn])
		edges.precise[fn] = append(known, callbackTargets(fn)...)
		edges.precise[fn] = append(edges.precise[fn], boundary.callbackMethods(fn)...)
		edges.withFallback[fn] = append(edges.precise[fn], fallback...)
	}
	return edges
}

func analysisFunctions(graph *callgraph.Graph, roots map[*ssa.Function]int) map[*ssa.Function]bool {
	functions := make(map[*ssa.Function]bool, len(graph.Nodes))
	for fn := range graph.Nodes {
		if fn != nil && len(fn.Blocks) > 0 {
			functions[fn] = true
		}
	}
	var include func(*ssa.Function)
	include = func(fn *ssa.Function) {
		if functions[fn] || len(fn.Blocks) == 0 {
			return
		}
		functions[fn] = true
		for _, target := range callbackTargets(fn) {
			include(target)
		}
	}
	for root := range roots {
		include(root)
	}
	return functions
}

func dispatchTargets(conservative, precise *callgraph.Node) (known, fallback []*ssa.Function) {
	resolved := make(map[ssa.CallInstruction]bool, len(precise.Out))
	for _, edge := range precise.Out {
		known = append(known, edge.Callee.Func)
		resolved[edge.Site] = true
	}
	// The bodies of dependencies are opaque. CHA remains the fallback when
	// VTA has no type or function flow for a call site.
	if conservative != nil {
		for _, edge := range conservative.Out {
			if !resolved[edge.Site] {
				fallback = append(fallback, edge.Callee.Func)
			}
		}
	}
	return known, fallback
}

func callbackTargets(fn *ssa.Function) []*ssa.Function {
	var targets []*ssa.Function
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			targets = append(targets, referencedFunctions(instr)...)
		}
	}
	return targets
}

func referencedFunctions(instr ssa.Instruction) []*ssa.Function {
	var stack [8]*ssa.Value
	var functions []*ssa.Function
	for _, value := range instr.Operands(stack[:0]) {
		if fn, ok := (*value).(*ssa.Function); ok {
			functions = append(functions, fn)
		}
	}
	return functions
}

type sourceBody struct {
	file       string
	start, end int
}

func bodyLocation(dir string, fn *ssa.Function) (sourceBody, bool) {
	syntax := fn.Syntax()
	switch syntax.(type) {
	case *ast.FuncDecl, *ast.FuncLit:
	default:
		return sourceBody{}, false
	}
	file := fn.Prog.Fset.File(syntax.Pos())
	if file == nil {
		return sourceBody{}, false
	}
	rel, err := filepath.Rel(dir, file.Name())
	name := filepath.ToSlash(rel)
	if err != nil || !filepath.IsLocal(rel) || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return sourceBody{}, false
	}
	return sourceBody{name, file.Offset(syntax.Pos()), file.Offset(syntax.End())}, true
}

type reachCount [nonCRUD + 1]int

type lifecycleRoot struct {
	method string
	role   int
}

// A body and its distinct lifecycle callers are shared across release targets.
// The flag records whether any target had a precise path from that caller.
type releaseCoverage map[sourceBody]map[lifecycleRoot]bool

func (coverage releaseCoverage) addTarget(dir string, roots map[*ssa.Function]int, edges providerGraphs) {
	locations := make(map[*ssa.Function]sourceBody, len(edges.precise))
	for fn := range edges.precise {
		if body, ok := bodyLocation(dir, fn); ok {
			locations[fn] = body
		}
	}
	for root, role := range roots {
		caller := lifecycleRoot{root.String(), role}
		precise := bodiesFromRoot(root, edges.precise, locations)
		for body := range bodiesFromRoot(root, edges.withFallback, locations) {
			callers := coverage[body]
			if callers == nil {
				callers = make(map[lifecycleRoot]bool)
				coverage[body] = callers
			}
			callers[caller] = callers[caller] || precise[body]
		}
	}
}

func bodiesFromRoot(root *ssa.Function, edges providerCallEdges, locations map[*ssa.Function]sourceBody) map[sourceBody]bool {
	seen := map[*ssa.Function]bool{root: true}
	bodies := make(map[sourceBody]bool)
	work := []*ssa.Function{root}
	for len(work) > 0 {
		fn := work[len(work)-1]
		work = work[:len(work)-1]
		if body, ok := locations[fn]; ok {
			bodies[body] = true
		}
		for _, next := range edges[fn] {
			if !seen[next] {
				seen[next] = true
				work = append(work, next)
			}
		}
	}
	return bodies
}

func (coverage releaseCoverage) bodiesByFile() map[string][]reachableBody {
	files := make(map[string][]reachableBody)
	for body, callers := range coverage {
		owners := releaseOwnerShares(callers)
		files[body.file] = append(files[body.file], reachableBody{body.start, body.end, owners})
	}
	for _, bodies := range files {
		slices.SortFunc(bodies, func(a, b reachableBody) int {
			return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
		})
	}
	return files
}

func releaseOwnerShares(callers map[lifecycleRoot]bool) shares {
	var precise, expanded reachCount
	for caller, exact := range callers {
		expanded[caller.role]++
		if exact {
			precise[caller.role]++
		}
	}
	return boundedOwnerShares(precise, expanded)
}

func boundedOwnerShares(precise, expanded reachCount) shares {
	if expanded[resource] == 0 {
		return expanded.ownerShares()
	}
	// A possible managed caller counts conservatively. Only precise paths
	// establish other callers that can reduce the managed share.
	precise[resource] = expanded[resource]
	return precise.ownerShares()
}

func (counts reachCount) ownerShares() shares {
	total := float64(counts[resource] + counts[dataSource] + counts[otherObject] + counts[nonCRUD])
	if total == 0 {
		return shares{}
	}
	return shares{float64(counts[resource]) / total, float64(counts[dataSource]) / total, float64(counts[otherObject]) / total}
}
