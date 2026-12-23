package main

import (
	"fmt"
	"slices"
	"strings"
)

type crudFileCounts struct {
	code, raw int
}

type crudFileChange struct {
	path          string
	before, after crudFileCounts
}

type providerSymbol struct {
	namedBody
	counted bool
}

func (f sourceFile) recordSymbols(decl *declaration, counted bool) {
	if f.symbols == nil {
		return
	}
	for _, symbol := range decl.symbols {
		f.symbols[symbol.identity] = providerSymbol{symbol, counted}
	}
}

type symbolLocation struct {
	file string
	providerSymbol
}

type providerCensus struct {
	files   map[string]sourceFile
	symbols map[ownerName]symbolLocation
}

func indexProvider(files []sourceFile, graphFiles map[string]crudFileCounts) providerCensus {
	index := providerCensus{make(map[string]sourceFile), make(map[ownerName]symbolLocation)}
	for _, file := range files {
		if _, inModule := graphFiles[file.Path]; graphFiles != nil && !inModule {
			continue
		}
		index.files[file.Path] = file
		for name, symbol := range file.symbols {
			key := ownerName{scope: file.dir, name: name}
			if old, found := index.symbols[key]; !found || !old.counted && (symbol.counted || file.Path < old.file) {
				index.symbols[key] = symbolLocation{file.Path, symbol}
			}
		}
	}
	return index
}

func movedOutOfCRUD(old sourceFile, head providerCensus) []string {
	var moved []string
	for identity, symbol := range old.symbols {
		next, found := head.symbols[ownerName{scope: old.dir, name: identity}]
		if !symbol.counted || !found || next.counted || !sameSource(symbol.body, next.body) {
			continue
		}
		switch {
		case old.Path != next.file:
			moved = append(moved, symbol.name+" to "+next.file)
		case !sameSource(symbol.signature, next.signature):
			moved = append(moved, symbol.name+" in "+old.Path+" (no longer counted)")
		}
	}
	slices.Sort(moved)
	return moved
}

func reviewCRUDFiles(base, head sizeSnapshot) []error {
	prior, next := indexProvider(base.files, base.graph.files), indexProvider(head.files, head.graph.files)
	moves := coveredOutOfCRUD(prior, next, head.graph)
	for _, old := range prior.files {
		if moved := movedOutOfCRUD(old, next); len(moved) > 0 {
			moves[old.Path] = append(moves[old.Path], moved...)
		}
	}
	for name, graphMoves := range graphCRUDMoves(base.graph, head.graph) {
		moves[name] = append(moves[name], graphMoves...)
	}
	var violations []error
	for name, moved := range moves {
		change := crudFileChange{name, reviewCRUDCounts(base, prior, name), reviewCRUDCounts(head, next, name)}
		slices.Sort(moved)
		violations = append(violations, crudFileViolation(change, slices.Compact(moved)))
	}
	slices.SortFunc(violations, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return violations
}

func reviewCRUDCounts(snapshot sizeSnapshot, legacy providerCensus, name string) crudFileCounts {
	if snapshot.graph.files != nil {
		return snapshot.graph.files[name]
	}
	file := legacy.files[name]
	return crudFileCounts{file.Code, file.RawCRUD}
}

func crudFileViolation(change crudFileChange, moved []string) error {
	return fmt.Errorf("R4: %s: code %d -> %d, raw CRUD %d -> %d, %s",
		change.path, change.before.code, change.after.code, change.before.raw, change.after.raw, strings.Join(moved, ", "))
}
