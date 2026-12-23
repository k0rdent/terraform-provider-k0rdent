package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

// The caps use the exact weighted census measured for v0.2.0. Recovery for
// interrupted pool growth and upgrades raised it from 3690.51, and the next
// release lowers it again.
const (
	weightedCRUDLimit = 4006.1290107602576
	crudPerTypeLimit  = 400.61290107602576
)

func checkCRUD(stdout io.Writer, current report) error {
	if current.Managed <= 0 {
		return errors.New("weighted CRUD requires at least one managed-resource documentation page")
	}
	w := cliout.New(stdout)
	w.Println("## Weighted CRUD (information only)")
	w.Println()
	w.Printf("Measured %d managed resources and %d raw CRUD lines.\n\n", current.Managed, current.RawCRUD)
	w.Println("| Measure | Current | Ceiling |")
	w.Println("| --- | ---: | ---: |")
	w.Printf("| Weighted CRUD lines | %.12f | %.12f |\n", current.WeightedCRUD, weightedCRUDLimit)
	w.Printf("| Weighted CRUD lines per resource | %.12f | %.12f |\n\n", current.WeightedCRUDPerResource, crudPerTypeLimit)
	if current.WeightedCRUD > weightedCRUDLimit {
		w.Printf("warning: weighted CRUD total %.17g exceeds %.17g\n", current.WeightedCRUD, weightedCRUDLimit)
	}
	if current.WeightedCRUDPerResource > crudPerTypeLimit {
		w.Printf("warning: weighted CRUD per resource %.17g exceeds %.17g\n", current.WeightedCRUDPerResource, crudPerTypeLimit)
	}
	return w.Err()
}

type rewriteScope struct {
	weights      map[string]float64
	writes       map[string]rewriteWrites
	Managed      int            `json:"managedResources"`
	ProductLines int            `json:"productCodeLines"`
	CodeLines    map[string]int `json:"codeLinesByScope"`
	TotalCode    int            `json:"totalCodeLines"`
	RawCRUD      int            `json:"rawCRUDLines"`
	Uncounted    int            `json:"linesOutsideRawCRUD"`
	WeightedCRUD float64        `json:"weightedCRUDLines"`
}

type declarationOrigins struct {
	counted    []string
	uncounted  []string
	identities map[string]string
}

type rewriteMove struct {
	From []string `json:"from"`
	To   []string `json:"to"`
}

type rewriteReport struct {
	RetainedWeight float64       `json:"reclassifiedWeightedLines"`
	Baseline       rewriteScope  `json:"baseline"`
	Candidate      rewriteScope  `json:"candidate"`
	Moves          []rewriteMove `json:"movedCRUD"`
	Reclassified   []string      `json:"reclassifiedCRUD"`
	Warning        string        `json:"warning,omitempty"`
}

func checkRewrite(stdout, stderr io.Writer, base, candidate fs.FS) error {
	result, err := compareRewrite(base, candidate)
	if err != nil {
		return err
	}
	result.Warning = result.savingsWarning()
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		return err
	}
	if len(result.Moves) > 0 {
		_, err := fmt.Fprintf(stderr, "warning: %d CRUD declaration(s) moved to uncounted Go files\n", len(result.Moves))
		return err
	}
	return nil
}

func compareRewrite(base, candidate fs.FS) (rewriteReport, error) {
	before, from, err := rewriteInventory(base)
	if err != nil {
		return rewriteReport{}, fmt.Errorf("read rewrite baseline: %w", err)
	}
	after, to, err := rewriteInventory(candidate)
	if err != nil {
		return rewriteReport{}, fmt.Errorf("read rewrite candidate: %w", err)
	}
	candidateCounted := countedRewriteLabels(to)
	moves, unchanged := movedRewriteDeclarations(from, to, candidateCounted)
	retained := retainedRewriteWeight(before, after, unchanged, candidateCounted)
	reclassified := slices.AppendSeq(make([]string, 0, len(retained)), maps.Keys(retained))
	slices.Sort(reclassified)
	r := rewriteReport{Baseline: before, Candidate: after, Moves: moves, Reclassified: reclassified}
	for _, label := range reclassified {
		r.RetainedWeight += retained[label]
	}
	return r, nil
}

func countedRewriteLabels(origins map[[32]byte]declarationOrigins) map[string]bool {
	candidateCounted := make(map[string]bool)
	for _, origin := range origins {
		for _, label := range origin.counted {
			candidateCounted[label] = true
		}
	}
	return candidateCounted
}

func movedRewriteDeclarations(from, to map[[32]byte]declarationOrigins, candidateCounted map[string]bool) ([]rewriteMove, []string) {
	moves := make([]rewriteMove, 0)
	reclassified := make([]string, 0)
	for hash, old := range from {
		next := to[hash]
		reportable := old
		reportable.counted = slices.DeleteFunc(slices.Clone(old.counted), func(label string) bool {
			return candidateCounted[label] && !slices.ContainsFunc(next.uncounted, func(moved string) bool {
				return path.Dir(moved) == path.Dir(label) && next.identities[moved] == old.identities[label]
			})
		})
		move, unchanged := compareRewriteOrigins(reportable, next)
		reclassified = append(reclassified, unchanged...)
		if len(next.counted) < len(old.counted) && len(move.From) > 0 && len(move.To) > 0 {
			moves = append(moves, move)
		}
	}
	slices.SortFunc(moves, func(a, b rewriteMove) int { return slices.Compare(a.From, b.From) })
	return moves, reclassified
}

func retainedRewriteWeight(before, after rewriteScope, reclassified []string, candidateCounted map[string]bool) map[string]float64 {
	retained := make(map[string]float64)
	for _, label := range reclassified {
		retained[label] = before.weights[label]
	}
	for label, old := range before.writes {
		next, found := after.writes[label]
		_, exact := retained[label]
		if !found || before.weights[label] == 0 || candidateCounted[label] || exact {
			continue
		}
		for method := range old.methods {
			if next.methods[method] {
				retained[label] = float64(next.lines) * old.share
				break
			}
		}
	}
	return retained
}

func (r rewriteReport) findings() []error {
	var warnings []error
	for _, move := range r.Moves {
		warnings = append(warnings, fmt.Errorf("R4: CRUD declaration moved to uncounted Go files: %s to %s",
			strings.Join(move.From, ", "), strings.Join(move.To, ", ")))
	}
	for _, label := range r.Reclassified {
		warnings = append(warnings, errors.New("R4: CRUD declaration reclassified in place: "+label))
	}
	return warnings
}

func compareRewriteOrigins(old, next declarationOrigins) (rewriteMove, []string) {
	removed := missingOrigins(old.counted, next.counted)
	added := missingOrigins(next.uncounted, old.uncounted)
	var reclassified []string
	for _, origin := range removed {
		if slices.Contains(added, origin) {
			reclassified = append(reclassified, origin)
		}
	}
	return rewriteMove{
		From: missingOrigins(removed, reclassified),
		To:   missingOrigins(added, reclassified),
	}, reclassified
}

func missingOrigins(one, other []string) []string {
	var missing []string
	for _, name := range one {
		if !slices.Contains(other, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

func rewriteInventory(tree fs.FS) (rewriteScope, map[[32]byte]declarationOrigins, error) {
	measured, err := frozenCensus(tree)
	if err != nil {
		return rewriteScope{}, nil, err
	}
	scope := rewriteScope{weights: map[string]float64{}, writes: map[string]rewriteWrites{}, Managed: measured.Managed, CodeLines: map[string]int{}, RawCRUD: measured.RawCRUD, WeightedCRUD: measured.WeightedCRUD}
	owned := map[string]map[string]bool{}
	for _, file := range measured.Files {
		if file.WeightedCRUD > 0 {
			owned[file.Path] = file.crudIdentities
			scope.weights[file.Path] = file.Share[resource]
		}
	}
	origins := map[[32]byte]declarationOrigins{}
	err = fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		switch {
		case walkErr != nil:
			return walkErr
		case name != "." && entry.IsDir() && !keepDir(entry.Name()):
			return fs.SkipDir
		case entry.IsDir() || !strings.HasSuffix(name, ".go"):
			return nil
		default:
			return classifyRewriteFile(tree, name, owned[name], origins, &scope)
		}
	})
	scope.Uncounted = scope.TotalCode - scope.RawCRUD
	return scope, origins, err
}

func classifyRewriteFile(tree fs.FS, name string, counted map[string]bool, origins map[[32]byte]declarationOrigins, scope *rewriteScope) error {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return err
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, raw, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	code, _ := sourceMasks(set, file, raw)
	lines := 0
	for line := range bytes.SplitSeq(code, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) > 0 {
			lines++
		}
	}
	scope.CodeLines[rewriteFileScope(name, raw)] += lines
	scope.TotalCode += lines
	scope.ProductLines += productLines(name, raw)
	for _, decl := range file.Decls {
		scope.measureRewriteDeclaration(name, decl, raw, set, counted)
		if err := registerRewriteDeclaration(decl, name, counted, origins); err != nil {
			return err
		}
	}
	return nil
}

func (scope *rewriteScope) measureRewriteDeclaration(name string, decl ast.Decl, raw []byte, set *token.FileSet, counted map[string]bool) {
	id := rewriteDeclarationIdentity(decl)
	fn, isFunc := decl.(*ast.FuncDecl)
	if counted[id] || isFunc && strings.HasPrefix(name, "internal/provider/") {
		body := raw[set.PositionFor(decl.Pos(), false).Offset:set.PositionFor(decl.End(), false).Offset]
		label := name + ":" + id
		n := productLines(name, body)
		if counted[id] {
			scope.weights[label] += float64(n) * scope.weights[name]
		}
		if isFunc && fn.Body != nil && n > 0 {
			if methods := rewriteWriteCalls(fn.Body, counted[id]); len(methods) > 0 {
				scope.writes[label] = rewriteWrites{methods, n, scope.weights[name]}
			}
		}
	}
}

func rewriteFileScope(name string, raw []byte) string {
	switch {
	case frozenGenerated.Match(raw[:min(len(raw), 4096)]):
		return "generated"
	case strings.HasSuffix(name, "_test.go"):
		return "tests"
	case strings.HasPrefix(name, "internal/k0rdent/"):
		return "apiClient"
	case strings.HasPrefix(name, "internal/tools/"):
		return "tools"
	default:
		return "other"
	}
}

func registerRewriteDeclaration(decl ast.Decl, name string, counted map[string]bool, origins map[[32]byte]declarationOrigins) error {
	identity := rewriteDeclarationIdentity(decl)
	if identity == "" {
		return nil
	}
	var canonical bytes.Buffer
	switch declaration := decl.(type) {
	case *ast.FuncDecl:
		if declaration.Body == nil {
			return nil
		}
		if err := printer.Fprint(&canonical, token.NewFileSet(), declaration.Type); err != nil {
			return err
		}
		if err := printer.Fprint(&canonical, token.NewFileSet(), declaration.Body); err != nil {
			return err
		}
	case *ast.GenDecl:
		if err := printer.Fprint(&canonical, token.NewFileSet(), declaration); err != nil {
			return err
		}
	default:
		return nil
	}
	hash := sha256.Sum256(canonical.Bytes())
	origin := origins[hash]
	if origin.identities == nil {
		origin.identities = make(map[string]string)
	}
	label := name + ":" + identity
	origin.identities[label] = identity
	if counted[identity] {
		origin.counted = append(origin.counted, label)
	} else {
		origin.uncounted = append(origin.uncounted, label)
	}
	origins[hash] = origin
	return nil
}

type rewriteWrites struct {
	methods map[string]bool
	lines   int
	share   float64
}

var writeMethod = rx(`^(Create|Update|Delete|Set|Patch|Put|Post|Apply|Replace|Add|Remove|Attach|Detach|Bind|Unbind|Assign|Unassign|Enable|Disable|Reset|Revoke|Grant)([A-Z0-9_]|$)`)

// Anchor each write to a counted API call. The replacement receiver can
// hide the client, so compare the called method within the same declaration.
func rewriteWriteCalls(body *ast.BlockStmt, counted bool) map[string]bool {
	methods := make(map[string]bool)
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok || !writeMethod.MatchString(sel.Sel.Name) {
			return true
		}
		if counted {
			var target bytes.Buffer
			if printer.Fprint(&target, token.NewFileSet(), sel) != nil || !apiCall.MatchString(target.String()+"(") {
				return true
			}
		}
		methods[sel.Sel.Name] = true
		return true
	})
	return methods
}
