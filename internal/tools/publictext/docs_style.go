package main

import (
	"bytes"
	"html"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const docsStyleFile = ".github/public-text/docs-style.tsv"

var docsMarkdown = goldmark.New(goldmark.WithExtensions(extension.Linkify))

var docsStyleRules = []struct {
	name string
	rx   *regexp.Regexp
}{
	{"em-dash", regexp.MustCompile(`—`)},
	{"semicolon", regexp.MustCompile(`;`)},
	{"vocabulary", regexp.MustCompile(`(?i)\b(?:delv(?:e|es|ed|ing)|tapestr(?:y|ies)|meticulous(?:ly)?|pivotal|intricate(?:ly)?|interplay|underscor(?:e|es|ed|ing)|garner(?:s|ed|ing)?|bolster(?:s|ed|ing)?|vibrant|bustling|multifaceted|seamless(?:ly)?|ever-evolving|leverag(?:e|es|ed|ing)|robust(?:ness|ly)?|utiliz(?:e|es|ed|ing)|holistic(?:ally)?|myriad|plethora|paradigm|synergy|realm|streamlin(?:e|es|ed|ing)|empower(?:s|ed|ing|ment)?|nuanc(?:e|es|ed)|landscape|testament|crucial)\b`)},
	{"vocabulary", regexp.MustCompile(`(?i)\b(?:quietly|valuable|enhanc(?:e|es|ed|ing)|enduring|align(?:s|ed)? with|showcas(?:e|es|ed|ing))\b`)},
	{"stock-phrase", regexp.MustCompile(`(?i)\b(?:(?:it is|it's) (?:worth noting|important to note)|at the end of the day|in today(?:'s|’s)|in conclusion|to summari[sz]e|here(?:'s|’s) the thing|let me be clear|at its core|as of my last update)\b`)},
	{"binary-contrast", regexp.MustCompile(`(?i)\b(?:not (?:just|only|merely) [^.!?]{1,100}(?:\bbut\b|, *it(?:'s|’s| is)\b)|(?:isn't|isn’t|is not) [^.!?]{1,100}(?:[.,] *it(?:'s|’s| is)\b|, *but\b)|not [^.!?]{1,80}\. *but\b)`)},
}

var docsEntity = regexp.MustCompile(`&(?:#[0-9]+|#[xX][0-9A-Fa-f]+|[A-Za-z][A-Za-z0-9]*);`)

type docsStyleKey struct{ path, rule string }

func docsStyle(args []string, out *cliout.Writer) (int, error) {
	countMode := len(args) == 1 && args[0] == "--counts"
	baseMode := len(args) == 2 && args[0] == "--base"
	if len(args) != 0 && !countMode && !baseMode {
		return 0, cantRun("use --docs-style [--counts | --base COMMIT]")
	}
	found, err := collectDocsStyle()
	if err != nil {
		return 0, err
	}
	counts := make(map[docsStyleKey]int, len(found))
	for key, locations := range found {
		counts[key] = len(locations)
	}
	if countMode {
		for _, key := range docsStyleKeys(counts) {
			out.Printf("%s\t%s\t%d\n", key.path, key.rule, counts[key])
		}
		return 0, nil
	}
	config, err := content(docsStyleFile, false)
	if err != nil {
		return 0, err
	}
	limits, err := parseDocsStyleCounts(config)
	if err != nil {
		return 0, err
	}
	failures := checkDocsStyleCounts(found, counts, limits, out)
	if baseMode {
		old, err := previousDocsStyleCounts(args[1])
		if err != nil {
			return 0, err
		}
		failures += checkDocsStyleBase(limits, old, out)
	}
	if failures == 0 {
		out.Printf("docs style: matched the ceiling for %d file and rule pairs\n", len(counts))
	}
	return failures, nil
}

func collectDocsStyle() (map[docsStyleKey][]int, error) {
	paths, err := trackedPaths([]string{"docs"}, false)
	if err != nil {
		return nil, err
	}
	found := map[docsStyleKey][]int{}
	for _, path := range paths {
		if !strings.HasSuffix(path, ".md") {
			continue
		}
		page, err := content(path, false)
		if err != nil {
			return nil, err
		}
		for rule, locations := range scanDocsStyle(page) {
			found[docsStyleKey{path, rule}] = locations
		}
	}
	return found, nil
}

func checkDocsStyleCounts(found map[docsStyleKey][]int, counts, limits map[docsStyleKey]int, out *cliout.Writer) int {
	var failures int
	for _, key := range docsStyleKeys(counts) {
		if counts[key] > limits[key] {
			failures++
			out.Printf("%s:%d: %s has %d hit(s), %d allowed\n", key.path, found[key][0], key.rule, counts[key], limits[key])
		}
	}
	if failures == 0 && !maps.Equal(counts, limits) {
		failures++
		out.Printf("Refresh %s to record the lower counts. Run 'make docs-style-baseline'.\n", docsStyleFile)
	}
	return failures
}

func checkDocsStyleBase(limits, old map[docsStyleKey]int, out *cliout.Writer) int {
	if old == nil {
		return 0
	}
	var failures int
	for _, key := range docsStyleKeys(limits) {
		if limits[key] > old[key] {
			failures++
			out.Printf("%s: %s ceiling rose from %d to %d\n", key.path, key.rule, old[key], limits[key])
		}
	}
	return failures
}

func docsStyleKeys[V any](entries map[docsStyleKey]V) []docsStyleKey {
	return slices.SortedFunc(maps.Keys(entries), func(a, b docsStyleKey) int {
		if a.path == b.path {
			return strings.Compare(a.rule, b.rule)
		}
		return strings.Compare(a.path, b.path)
	})
}

func parseDocsStyleCounts(data []byte) (map[docsStyleKey]int, error) {
	if data == nil {
		return nil, cantRun("%s is missing", docsStyleFile)
	}
	counts := map[docsStyleKey]int{}
	for _, line := range nonEmpty(strings.Split(string(data), "\n")) {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || !strings.HasPrefix(fields[0], "docs/") {
			return nil, cantRun("invalid docs style count %q", line)
		}
		key := docsStyleKey{fields[0], fields[1]}
		count, err := strconv.Atoi(fields[2])
		if err != nil || count < 1 || counts[key] > 0 {
			return nil, cantRun("invalid or repeated docs style count %q", line)
		}
		counts[key] = count
	}
	return counts, nil
}

func previousDocsStyleCounts(base string) (map[docsStyleKey]int, error) {
	if base == strings.Repeat("0", 40) {
		return nil, nil
	}
	commit, err := git("rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(string(commit))
	entry, err := git("ls-tree", id, "--", docsStyleFile)
	if err != nil || len(entry) == 0 {
		return nil, err
	}
	raw, err := git("show", id+":"+docsStyleFile)
	if err != nil {
		return nil, err
	}
	return parseDocsStyleCounts(raw)
}

func scanDocsStyle(page []byte) map[string][]int {
	source, skippedLines := docsBody(page)
	document := docsMarkdown.Parser().Parse(text.NewReader(source))
	found := map[string][]int{}
	scanDocsBlocks(document, source, skippedLines, found)
	return found
}

func scanDocsBlocks(node ast.Node, source []byte, skippedLines int, found map[string][]int) {
	switch node.Kind() {
	case ast.KindParagraph, ast.KindTextBlock, ast.KindHeading:
		scanDocsParagraph(node, source, skippedLines, found)
	default:
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			scanDocsBlocks(child, source, skippedLines, found)
		}
	}
}

func scanDocsParagraph(node ast.Node, source []byte, skippedLines int, found map[string][]int) {
	if node.Lines().Len() == 0 {
		return
	}
	start := node.Lines().At(0).Start
	line := skippedLines + bytes.Count(source[:start], []byte{'\n'}) + 1
	prose := docsProse(node, source)
	for _, rule := range docsStyleRules {
		for range rule.rx.FindAllStringIndex(prose, -1) {
			found[rule.name] = append(found[rule.name], line)
		}
	}
	if node.Parent().Kind() == ast.KindListItem && docsBoldLabel(node.FirstChild(), source) {
		found["bold-label"] = append(found["bold-label"], line)
	}
}

func docsBody(page []byte) ([]byte, int) {
	normalized := bytes.ReplaceAll(page, []byte("\r\n"), []byte("\n"))
	if !bytes.HasPrefix(normalized, []byte("---\n")) {
		return normalized, 0
	}
	end := bytes.Index(normalized[4:], []byte("\n---\n"))
	if end < 0 {
		return normalized, 0
	}
	start := 4 + end + len("\n---\n")
	return normalized[start:], bytes.Count(normalized[:start], []byte{'\n'})
}

func docsProse(node ast.Node, source []byte) string {
	var prose strings.Builder
	appendDocsProse(&prose, node, source)
	decoded := docsEntity.ReplaceAllStringFunc(prose.String(), func(entity string) string {
		value := html.UnescapeString(entity)
		if entity == value {
			return entity
		}
		return strings.ReplaceAll(value, ";", " ")
	})
	return strings.Join(strings.Fields(decoded), " ")
}

func appendDocsProse(prose *strings.Builder, node ast.Node, source []byte) {
	switch part := node.(type) {
	case *ast.CodeSpan, *ast.AutoLink, *ast.Image:
		prose.WriteByte(' ')
	case *ast.Text:
		prose.Write(part.Segment.Value(source))
		if part.SoftLineBreak() || part.HardLineBreak() {
			prose.WriteByte(' ')
		}
	case *ast.String:
		prose.Write(part.Value)
	default:
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			appendDocsProse(prose, child, source)
		}
	}
}

func docsBoldLabel(first ast.Node, source []byte) bool {
	strong, ok := first.(*ast.Emphasis)
	if !ok || strong.Level != 2 {
		return false
	}
	if strings.HasSuffix(docsProse(strong, source), ":") {
		return true
	}
	next, ok := strong.NextSibling().(*ast.Text)
	return ok && strings.HasPrefix(strings.TrimSpace(string(next.Segment.Value(source))), ":")
}
