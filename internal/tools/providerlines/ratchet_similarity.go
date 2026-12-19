package main

import (
	"bytes"
	"go/scanner"
	"go/token"
	"slices"
	"strings"
)

type bodyToken struct {
	kind    token.Token
	literal string
}

const bodyWindow = 4

type bodyWindows map[[bodyWindow]bodyToken]int

func sourceTokens(source []byte) []bodyToken {
	file := token.NewFileSet().AddFile("", -1, len(source))
	var lex scanner.Scanner
	lex.Init(file, source, nil, 0)
	var tokens []bodyToken
	for {
		_, kind, literal := lex.Scan()
		switch kind {
		case token.EOF:
			return tokens
		case token.SEMICOLON:
			continue
		}
		tokens = append(tokens, bodyToken{kind, literal})
	}
}

func sameSource(before, after []byte) bool {
	return bytes.Equal(before, after) || slices.Equal(sourceTokens(before), sourceTokens(after))
}

func normalizedTokens(source []byte, receiver string) []bodyToken {
	tokens := sourceTokens(source)
	normalized := make([]bodyToken, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		if receiverPrefix(tokens, i, receiver) {
			i++
			continue
		}
		item := tokens[i]
		if item.kind == token.IDENT {
			item.literal = ""
		}
		normalized = append(normalized, item)
	}
	return normalized
}

func receiverPrefix(tokens []bodyToken, i int, receiver string) bool {
	return receiver != "" && tokens[i] == (bodyToken{token.IDENT, receiver}) &&
		i+1 < len(tokens) && tokens[i+1].kind == token.PERIOD && (i == 0 || tokens[i-1].kind != token.PERIOD)
}

func windowsOfBody(body namedBody) bodyWindows {
	return windowsWithReceiver(body, "")
}

func windowsWithReceiver(body namedBody, receiver string) bodyWindows {
	tokens := normalizedTokens(body.body, receiver)
	windows := make(bodyWindows)
	switch {
	case len(tokens) >= bodyWindow:
		for i := bodyWindow; i <= len(tokens); i++ {
			windows[[bodyWindow]bodyToken(tokens[i-bodyWindow:i])]++
		}
	case len(tokens) > 0:
		windows[shortBody(tokens)]++
	}
	// Long literals are already part of the enclosing body's windows. Add
	// whole-body keys for short literals so short functions can match them.
	for _, literal := range body.literals {
		tokens := normalizedTokens(literal, receiver)
		if len(tokens) < bodyWindow {
			windows[shortBody(tokens)]++
		}
	}
	return windows
}

func shortBody(tokens []bodyToken) [bodyWindow]bodyToken {
	var window [bodyWindow]bodyToken
	copy(window[:], tokens)
	return window
}

func (windows bodyWindows) remove(prior bodyWindows) {
	for key, count := range prior {
		if windows[key] <= count {
			delete(windows, key)
		} else {
			windows[key] -= count
		}
	}
}

func (windows bodyWindows) overlap(other bodyWindows) (common, total int) {
	for key, count := range windows {
		common += min(count, other[key])
		total += count
	}
	return common, total
}

type uncountedChange struct {
	added, receiverAware bodyWindows
	destinations         []changedBody
}

type changedBody struct {
	location, receiverType string
	extractionName         string
	windows, receiverAware bodyWindows
}

func newUncountedWindows(base, head providerCensus, graph graphCensus) map[string]uncountedChange {
	packages := map[string]uncountedChange{}
	for key, current := range head.symbols {
		extraction := namedExtraction(current)
		// A neutral helper whose entire share is managed CRUD cannot supply
		// evidence that another declaration's body became uncounted.
		if extraction == "" && graph.declarations[graphKey{current.file, current.name}].managedShare == 1 {
			continue
		}
		prior := base.symbols[key].providerSymbol
		added := newlyUncounted(prior, current.providerSymbol, false)
		if len(added) == 0 {
			continue
		}
		change, exists := packages[key.scope]
		if !exists {
			change.added = make(bodyWindows)
			change.receiverAware = make(bodyWindows)
		}
		candidate := changedBody{
			location: current.file + ":" + current.name, extractionName: extraction,
			windows: added, receiverAware: added,
		}
		if current.receiver != "" {
			candidate.receiverType, _, _ = strings.Cut(current.identity, ".")
			candidate.receiverAware = newlyUncounted(prior, current.providerSymbol, true)
		}
		change.added.add(added)
		change.receiverAware.add(candidate.receiverAware)
		change.destinations = append(change.destinations, candidate)
		packages[key.scope] = change
	}
	return packages
}

func (windows bodyWindows) add(other bodyWindows) {
	for key, count := range other {
		windows[key] += count
	}
}

func newlyUncounted(prior, current providerSymbol, receiverAware bool) bodyWindows {
	if current.counted || sameSource(prior.body, current.body) {
		return nil
	}
	priorReceiver, currentReceiver := "", ""
	if receiverAware {
		priorReceiver, currentReceiver = prior.receiver, current.receiver
	}
	added := windowsWithReceiver(current.namedBody, currentReceiver)
	if !prior.counted && len(prior.body) > 0 {
		added.remove(windowsWithReceiver(prior.namedBody, priorReceiver))
	}
	return added
}

func coveredOutOfCRUD(base, head providerCensus, graph graphCensus) map[string][]string {
	newUncounted := newUncountedWindows(base, head, graph)
	moved := map[string][]string{}
	for key, old := range base.symbols {
		if !old.counted || len(newUncounted) == 0 || len(old.body) == 0 {
			continue
		}
		next := head.symbols[key]
		if sameSource(old.body, next.body) {
			continue
		}
		removed := windowsOfBody(old.namedBody)
		literals := old.literals
		if next.counted {
			removed.remove(windowsOfBody(next.namedBody))
			literals = removedCallbacks(old.literals, next.literals)
		}
		// Match each destination package on its own so unrelated additions in
		// different packages cannot combine into one match.
		var destinations []string
		for _, change := range newUncounted {
			destinations = append(destinations, change.coveredDestinations(removed, literals)...)
		}
		if len(destinations) == 0 && len(next.body) > 0 {
			destinations = extractedDestinations(old, next, newUncounted[key.scope].destinations)
		}
		if len(destinations) > 0 {
			slices.Sort(destinations)
			moved[old.file] = append(moved[old.file], old.name+" to "+strings.Join(destinations, " + ")+" (covered body content)")
		}
	}
	return moved
}

func namedExtraction(symbol symbolLocation) string {
	if len(symbol.signature) == 0 || symbol.receiver != "" {
		return ""
	}
	bucket := firstBucket(declaredRules, symbol.name)
	if bucket == 0 {
		bucket = firstBucket(remainingNameRules, symbol.name)
	}
	if bucket == schema || bucket == guard || bucket == wait {
		return symbol.name
	}
	return ""
}

func extractedDestinations(old, next symbolLocation, candidates []changedBody) []string {
	before, after := sourceTokens(old.body), sourceTokens(next.body)
	removed := windowsOfBody(old.namedBody)
	removed.remove(windowsOfBody(next.namedBody))
	var destinations []string
	for _, candidate := range candidates {
		name := candidate.extractionName
		if name == "" || !callsByName(after, name) || callsByName(before, name) {
			continue
		}
		// An extraction wraps the old fragment in a new signature and body.
		// Require most of that helper to come from the source it replaces.
		common, total := candidate.windows.overlap(removed)
		if common >= 8 && 3*common >= 2*total {
			destinations = append(destinations, candidate.location)
		}
	}
	return destinations
}

func callsByName(tokens []bodyToken, name string) bool {
	for i := 1; i < len(tokens); i++ {
		if tokens[i].kind == token.LPAREN && tokens[i-1] == (bodyToken{token.IDENT, name}) {
			return true
		}
	}
	return false
}

func removedCallbacks(old, current [][]byte) [][]byte {
	remaining := slices.Clone(current)
	var removed [][]byte
	for _, literal := range old {
		match := slices.IndexFunc(remaining, func(body []byte) bool { return sameSource(literal, body) })
		if match < 0 {
			removed = append(removed, literal)
		} else {
			remaining = slices.Delete(remaining, match, match+1)
		}
	}
	return removed
}

func enoughCoverage(removed, added bodyWindows) bool {
	common, total := removed.overlap(added)
	// Require 80% of the removed windows. Unrelated additions to a destination
	// and splitting the move among destinations cannot dilute coverage.
	return total > 0 && 5*common >= 4*total
}

func (change uncountedChange) coveredDestinations(removed bodyWindows, literals [][]byte) []string {
	receiverAware := !enoughCoverage(removed, change.added)
	if receiverAware && !enoughCoverage(removed, change.receiverAware) {
		return matchingCallbackMethods(literals, change.destinations)
	}
	var destinations []string
	for _, candidate := range change.destinations {
		windows := candidate.windows
		if receiverAware {
			windows = candidate.receiverAware
		}
		if n, _ := removed.overlap(windows); n > 0 {
			destinations = append(destinations, candidate.location)
		}
	}
	slices.Sort(destinations)
	return slices.Compact(destinations)
}

type callbackMatch struct {
	index  int
	method string
}

func matchingCallbackMethods(literals [][]byte, destinations []changedBody) []string {
	if len(literals) < 2 {
		return nil
	}
	// Turning callbacks into receiver methods removes their inline signatures
	// and can replace intervening statements. Require two nontrivial callback
	// matches with distinct methods on the same receiver as separate evidence.
	groups := collectCallbackMatches(literals, destinations)
	var matched []string
	for _, group := range groups {
		if distinctCallbackMethods(group) {
			for _, match := range group {
				matched = append(matched, match.method)
			}
		}
	}
	slices.Sort(matched)
	return slices.Compact(matched)
}

func collectCallbackMatches(literals [][]byte, destinations []changedBody) map[string][]callbackMatch {
	groups := map[string][]callbackMatch{}
	for index, literal := range literals {
		windows := windowsOfBody(namedBody{body: literal})
		if len(windows) < bodyWindow {
			continue
		}
		for _, method := range destinations {
			if method.receiverType != "" && enoughCoverage(windows, method.receiverAware) {
				groups[method.receiverType] = append(groups[method.receiverType], callbackMatch{index, method.location})
			}
		}
	}
	return groups
}

func distinctCallbackMethods(group []callbackMatch) bool {
	for _, first := range group {
		for _, second := range group {
			if first.index != second.index && first.method != second.method {
				return true
			}
		}
	}
	return false
}
