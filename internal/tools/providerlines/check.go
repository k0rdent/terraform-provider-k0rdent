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
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

// The caps use the exact weighted census of the baseline commit 7509278b.
const (
	weightedCRUDLimit = 3690.5102252197557
	crudPerTypeLimit  = 369.0510225219756
)

func checkCRUD(stdout io.Writer, current report) error {
	if current.Managed <= 0 {
		return errors.New("weighted CRUD requires at least one managed-resource documentation page")
	}
	w := cliout.New(stdout)
	w.Println("## Weighted CRUD")
	w.Println()
	w.Printf("Measured %d managed resources and %d raw CRUD lines.\n\n", current.Managed, current.RawCRUD)
	w.Println("| Measure | Current | Ceiling |")
	w.Println("| --- | ---: | ---: |")
	w.Printf("| Weighted CRUD lines | %.12f | %.12f |\n", current.WeightedCRUD, weightedCRUDLimit)
	w.Printf("| Weighted CRUD lines per resource | %.12f | %.12f |\n\n", current.WeightedCRUDPerResource, crudPerTypeLimit)
	var violations []error
	if current.WeightedCRUD > weightedCRUDLimit {
		violations = append(violations, fmt.Errorf("weighted CRUD total %.17g exceeds %.17g", current.WeightedCRUD, weightedCRUDLimit))
	}
	if current.WeightedCRUDPerResource > crudPerTypeLimit {
		violations = append(violations, fmt.Errorf("weighted CRUD per resource %.17g exceeds %.17g", current.WeightedCRUDPerResource, crudPerTypeLimit))
	}
	return errors.Join(append(violations, w.Err())...)
}

type rewriteScope struct {
	CodeLines    map[string]int `json:"codeLinesByScope"`
	TotalCode    int            `json:"totalCodeLines"`
	RawCRUD      int            `json:"rawCRUDLines"`
	Uncounted    int            `json:"linesOutsideRawCRUD"`
	WeightedCRUD float64        `json:"weightedCRUDLines"`
}

type declarationOrigins struct {
	counted   []string
	uncounted []string
}

type rewriteMove struct {
	From []string `json:"from"`
	To   []string `json:"to"`
}

func checkRewrite(stdout io.Writer, base, candidate fs.FS) error {
	before, from, err := rewriteInventory(base)
	if err != nil {
		return fmt.Errorf("read rewrite baseline: %w", err)
	}
	after, to, err := rewriteInventory(candidate)
	if err != nil {
		return fmt.Errorf("read rewrite candidate: %w", err)
	}
	moves := make([]rewriteMove, 0)
	reclassified := make([]string, 0)
	for hash, old := range from {
		next := to[hash]
		move, unchanged := compareRewriteOrigins(old, next)
		reclassified = append(reclassified, unchanged...)
		if len(next.counted) < len(old.counted) && len(move.From) > 0 && len(move.To) > 0 {
			moves = append(moves, move)
		}
	}
	slices.SortFunc(moves, func(a, b rewriteMove) int { return slices.Compare(a.From, b.From) })
	slices.Sort(reclassified)
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	err = enc.Encode(struct {
		Baseline     rewriteScope  `json:"baseline"`
		Candidate    rewriteScope  `json:"candidate"`
		Moves        []rewriteMove `json:"movedCRUD"`
		Reclassified []string      `json:"reclassifiedCRUD"`
	}{before, after, moves, reclassified})
	if len(moves) > 0 {
		return errors.Join(err, fmt.Errorf("%d CRUD declaration(s) moved to uncounted Go files", len(moves)))
	}
	return err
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
	measured, err := measure(tree)
	if err != nil {
		return rewriteScope{}, nil, err
	}
	scope := rewriteScope{CodeLines: map[string]int{}, RawCRUD: measured.RawCRUD, WeightedCRUD: measured.WeightedCRUD}
	owned := map[string]map[string]bool{}
	for _, file := range measured.Files {
		if file.WeightedCRUD > 0 {
			owned[file.Path] = file.crudFunctions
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
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if ok && function.Body != nil {
			if err := registerRewriteFunction(set, function, name, raw, counted, origins); err != nil {
				return err
			}
		}
	}
	return nil
}

func rewriteFileScope(name string, raw []byte) string {
	switch {
	case generated.Match(raw[:min(len(raw), 4096)]):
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

func registerRewriteFunction(set *token.FileSet, function *ast.FuncDecl, name string, raw []byte, counted map[string]bool, origins map[[32]byte]declarationOrigins) error {
	header := raw[set.PositionFor(function.Pos(), false).Offset:set.PositionFor(function.Body.Pos(), false).Offset]
	info := funcHead.FindSubmatch(header)
	identity := "." + function.Name.Name
	if info != nil {
		identity = string(info[1]) + "." + function.Name.Name
	}
	var canonical bytes.Buffer
	if err := printer.Fprint(&canonical, token.NewFileSet(), function.Type); err != nil {
		return err
	}
	if err := printer.Fprint(&canonical, token.NewFileSet(), function.Body); err != nil {
		return err
	}
	hash := sha256.Sum256(canonical.Bytes())
	origin := origins[hash]
	label := name + ":" + strings.TrimPrefix(identity, ".")
	if counted[identity] {
		origin.counted = append(origin.counted, label)
	} else {
		origin.uncounted = append(origin.uncounted, label)
	}
	origins[hash] = origin
	return nil
}
