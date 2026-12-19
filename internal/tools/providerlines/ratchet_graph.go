package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strconv"
	"strings"
)

type graphCensus struct {
	files        map[string]crudFileCounts
	generated    map[string]bool
	declarations map[graphKey]graphDeclaration
}

type graphKey struct {
	file, name string
}

func (key graphKey) String() string { return key.file + ":" + key.name }

type graphDeclaration struct {
	body         namedBody
	graphCounted bool
	managedShare float64
}

func loadGraphCensus(tree fs.FS, reached map[string][]reachableBody) (graphCensus, error) {
	census := graphCensus{map[string]crudFileCounts{}, map[string]bool{}, map[graphKey]graphDeclaration{}}
	err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return censusDirectory(tree, name)
		}
		if entry.Type().IsRegular() && strings.HasSuffix(name, ".go") {
			return census.readFile(tree, name, reached[name])
		}
		return nil
	})
	return census, err
}

func (census graphCensus) readFile(tree fs.FS, name string, reached []reachableBody) error {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return err
	}
	set := token.NewFileSet()
	node, err := parser.ParseFile(set, name, raw, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	generated := isGenerated(raw)
	file := set.File(node.Pos())
	var counted []reachableBody
	if !generated && sdkLineScope(name) == "" {
		counted = reached
	}
	counts, err := measureSyntax(set, node, counted)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	census.files[name], census.generated[name] = crudFileCounts{counts.code, counts.raw}, generated
	source := graphSource{name: name, raw: raw, file: file, generated: generated, owners: spanOwnership(reached)}
	source.inventory(node, census.declarations)
	return nil
}

type graphSource struct {
	name      string
	raw       []byte
	file      *token.File
	generated bool
	owners    map[bodySpan]shares
}

func (source graphSource) inventory(file *ast.File, declarations map[graphKey]graphDeclaration) {
	identities := map[string]int{}
	for _, node := range file.Decls {
		name := rewriteDeclarationIdentity(node)
		if name == "" {
			continue
		}
		identities[name]++
		if identities[name] > 1 {
			name += "#" + strconv.Itoa(identities[name])
		}
		if fn, ok := node.(*ast.FuncDecl); ok && fn.Body != nil {
			source.addBody(fn, fn.Body, name, graphReceiver(fn), declarations)
		} else {
			source.addLiterals(directLiterals(node), name, declarations)
		}
	}
}

func graphReceiver(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 || len(fn.Recv.List[0].Names) == 0 {
		return ""
	}
	return fn.Recv.List[0].Names[0].Name
}

func (source graphSource) addBody(node ast.Node, body *ast.BlockStmt, name, receiver string, declarations map[graphKey]graphDeclaration) {
	start, end := source.file.Offset(node.Pos()), source.file.Offset(node.End())
	owners := source.owners[bodySpan{start, end}]
	managed := owners[resource]
	if source.generated || sdkLineScope(source.name) != "" {
		managed = 0
	}
	literals := directLiterals(body)
	bodyText := source.ownBody(body, literals)
	declarations[graphKey{source.name, name}] = graphDeclaration{
		body:         namedBody{body: bodyText, receiver: receiver},
		graphCounted: !source.generated && owners != (shares{}),
		managedShare: managed,
	}
	source.addLiterals(literals, name, declarations)
}

func (source graphSource) ownBody(body *ast.BlockStmt, literals []*ast.FuncLit) []byte {
	start, end := source.file.Offset(body.Pos()), source.file.Offset(body.End())
	raw := source.raw[start:end]
	if len(literals) == 0 {
		return raw
	}
	// Each literal has its own graph owners. Its tokens must not count for
	// a second time as part of the enclosing declaration.
	raw = bytes.Clone(raw)
	for _, nested := range literals {
		from, to := source.file.Offset(nested.Pos())-start, source.file.Offset(nested.End())-start
		blank(raw[from:to])
	}
	return raw
}

func (source graphSource) addLiterals(literals []*ast.FuncLit, parent string, declarations map[graphKey]graphDeclaration) {
	for index, literal := range literals {
		name := parent + "$" + strconv.Itoa(index+1)
		source.addBody(literal, literal.Body, name, "", declarations)
	}
}

func directLiterals(node ast.Node) []*ast.FuncLit {
	var children []*ast.FuncLit
	ast.Inspect(node, func(child ast.Node) bool {
		if literal, ok := child.(*ast.FuncLit); ok {
			children = append(children, literal)
			return false
		}
		return true
	})
	return children
}

type graphDestination struct {
	key             graphKey
	share           float64
	added           bodyWindows
	withoutReceiver bodyWindows
}

func graphCRUDMoves(base, head graphCensus) map[string][]string {
	destinations := graphDestinations(base, head)
	generatedBodies := generatedGraphBodies(base, head)
	moved := map[string][]string{}
	generated := map[string]bool{}
	for key, before := range base.declarations {
		next := head.declarations[key]
		if before.graphCounted && head.generated[key.file] && len(next.body.body) != 0 {
			generated[key.file] = true
			continue
		}
		if before.graphCounted && !next.graphCounted && len(generatedBodies) != 0 {
			locations := matchingGeneratedBodies(key, before, generatedBodies)
			if len(locations) != 0 {
				moved[key.file] = append(moved[key.file], key.name+" to "+strings.Join(locations, " + ")+" (graph-counted code became generated)")
				continue
			}
		}
		if move := graphManagedShareMove(key, before, next, destinations, head.declarations); move != "" {
			moved[key.file] = append(moved[key.file], move)
		}
	}
	for file := range generated {
		moved[file] = append(moved[file], "graph-counted code became generated")
	}
	for _, found := range moved {
		slices.Sort(found)
	}
	return moved
}

type graphGeneratedBody struct {
	key    graphKey
	tokens []bodyToken
}

func generatedGraphBodies(base, head graphCensus) []graphGeneratedBody {
	var generated []graphGeneratedBody
	for key, next := range head.declarations {
		if head.generated[key.file] && (!base.generated[key.file] || !sameSource(base.declarations[key].body.body, next.body.body)) {
			generated = append(generated, graphGeneratedBody{key, normalizedTokens(next.body.body, "")})
		}
	}
	return generated
}

func matchingGeneratedBodies(key graphKey, before graphDeclaration, generated []graphGeneratedBody) []string {
	old := normalizedTokens(before.body.body, "")
	var locations []string
	for _, candidate := range generated {
		if (key.name == candidate.key.name || len(old) >= 2*bodyWindow) && slices.Equal(old, candidate.tokens) {
			locations = append(locations, candidate.key.String())
		}
	}
	slices.Sort(locations)
	return locations
}

func graphManagedShareMove(key graphKey, before, next graphDeclaration, destinations []graphDestination, head map[graphKey]graphDeclaration) string {
	if before.managedShare == 0 {
		return ""
	}
	if sameSource(before.body.body, next.body.body) {
		if before.managedShare > next.managedShare {
			return fmt.Sprintf("%s in %s lost managed share %.6g -> %.6g", key.name, key.file, before.managedShare, next.managedShare)
		}
		return ""
	}
	locations := graphBodyDestinations(before, next, destinations, head)
	if len(locations) > 0 {
		return key.name + " to " + strings.Join(locations, " + ") + " (lower managed share)"
	}
	return ""
}

func graphDestinations(base, head graphCensus) []graphDestination {
	var destinations []graphDestination
	for key, current := range head.declarations {
		prior := base.declarations[key]
		if prior.managedShare == current.managedShare && sameSource(prior.body.body, current.body.body) {
			continue
		}
		added, normalized := windowsOfBody(current.body), windowsWithReceiver(current.body, current.body.receiver)
		if prior.managedShare == current.managedShare {
			added.remove(windowsOfBody(prior.body))
			normalized.remove(windowsWithReceiver(prior.body, prior.body.receiver))
		}
		destinations = append(destinations, graphDestination{key, current.managedShare, added, normalized})
	}
	return destinations
}

func graphBodyDestinations(before, next graphDeclaration, destinations []graphDestination, head map[graphKey]graphDeclaration) []string {
	removed := windowsOfBody(before.body)
	if next.managedShare >= before.managedShare {
		removed.remove(windowsOfBody(next.body))
	}
	// If the content remains counted at its previous weight, a rewrite has
	// preserved the measure even if it uses a different declaration.
	for _, candidate := range destinations {
		if candidate.share >= before.managedShare {
			removed.remove(candidate.added)
		}
	}
	matches := graphLowerShareMatches(removed, before.managedShare, destinations)
	if len(matches) > 0 || next.managedShare >= before.managedShare {
		return matches
	}
	// A surviving verbatim copy is evidence even when the destination
	// already existed. Require enough windows to distinguish it from a
	// common short body, and ignore copies still counted at the old share.
	if len(removed) >= bodyWindow {
		return graphExactCopies(before, head)
	}
	return nil
}

func graphExactCopies(before graphDeclaration, head map[graphKey]graphDeclaration) []string {
	var locations []string
	for key, declaration := range head {
		if bytes.Equal(before.body.body, declaration.body.body) {
			if declaration.managedShare >= before.managedShare {
				return nil
			}
			locations = append(locations, key.String())
		}
	}
	slices.Sort(locations)
	return locations
}

func graphLowerShareMatches(removed bodyWindows, previousShare float64, destinations []graphDestination) []string {
	if len(removed) == 0 {
		return nil
	}
	added, normalized := make(bodyWindows), make(bodyWindows)
	for _, candidate := range destinations {
		if candidate.share < previousShare {
			added.add(candidate.added)
			normalized.add(candidate.withoutReceiver)
		}
	}
	receiverAware := !enoughCoverage(removed, added)
	if receiverAware && !enoughCoverage(removed, normalized) {
		return nil
	}
	var locations []string
	for _, candidate := range destinations {
		if candidate.share >= previousShare {
			continue
		}
		windows := candidate.added
		if receiverAware {
			windows = candidate.withoutReceiver
		}
		if common, _ := removed.overlap(windows); common > 0 {
			locations = append(locations, candidate.key.String())
		}
	}
	slices.Sort(locations)
	return locations
}
