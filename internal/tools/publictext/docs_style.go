package main

import (
	"bytes"
	"errors"
	"html"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/gitread"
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

type docsStyleKey struct{ path, rule, sentence string }

type docsStyleHit struct{ line, words int }

func docsStyle(args []string, out *cliout.Writer) (int, error) {
	countMode := len(args) == 1 && args[0] == "--counts"
	baseMode := len(args) == 2 && args[0] == "--base"
	if len(args) != 0 && !countMode && !baseMode {
		return 0, cantRun("use --docs-style [--counts | --base COMMIT]")
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return 0, err
	}
	defer root.Close()
	found, err := collectDocsStyle(root)
	if err != nil {
		return 0, err
	}
	counts := make(map[docsStyleKey]int, len(found))
	for key, locations := range found {
		counts[key] = len(locations)
	}
	if countMode {
		printDocsStyleCounts(counts, out)
		return 0, nil
	}
	config, err := content(root, docsStyleFile, false)
	if err != nil {
		return 0, err
	}
	limits, err := parseDocsStyleCounts(config)
	if err != nil {
		return 0, err
	}
	failures := checkDocsStyleCounts(found, counts, limits, out)
	if baseMode {
		old, err := previousDocsStyleCounts(args[1], limits)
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

func printDocsStyleCounts(counts map[docsStyleKey]int, out *cliout.Writer) {
	for _, key := range docsStyleKeys(counts) {
		if key.rule == schemaSentenceRule {
			out.Printf("%s\t%s\t%s\n", key.path, key.rule, key.sentence)
		} else {
			out.Printf("%s\t%s\t%d\n", key.path, key.rule, counts[key])
		}
	}
}

func collectDocsStyle(root *os.Root) (map[docsStyleKey][]docsStyleHit, error) {
	paths, err := trackedPaths([]string{"docs"}, false)
	if err != nil {
		return nil, err
	}
	found := map[docsStyleKey][]docsStyleHit{}
	for _, path := range paths {
		if !strings.HasSuffix(path, ".md") {
			continue
		}
		page, err := content(root, path, false)
		if err != nil {
			return nil, err
		}
		rules, sentences := scanDocsStyle(page)
		for rule, locations := range rules {
			key := docsStyleKey{path: path, rule: rule}
			for _, line := range locations {
				found[key] = append(found[key], docsStyleHit{line: line})
			}
		}
		for _, hit := range sentences {
			key := docsStyleKey{path, schemaSentenceRule, hit.sentence}
			found[key] = append(found[key], docsStyleHit{hit.line, hit.words})
		}
	}
	return found, nil
}

func checkDocsStyleCounts(found map[docsStyleKey][]docsStyleHit, counts, limits map[docsStyleKey]int, out *cliout.Writer) int {
	var failures int
	for _, key := range docsStyleKeys(counts) {
		if counts[key] <= limits[key] {
			continue
		}
		failures++
		if key.rule == schemaSentenceRule {
			for _, hit := range found[key][limits[key]:] {
				out.Printf("%s:%d: %s has %d words (limit %d): %s\n", key.path, hit.line, key.rule, hit.words, schemaSentenceLimit, key.sentence)
			}
		} else {
			out.Printf("%s:%d: %s has %d hit(s), %d allowed\n", key.path, found[key][0].line, key.rule, counts[key], limits[key])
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
		if limits[key] <= old[key] {
			continue
		}
		failures++
		if key.rule == schemaSentenceRule {
			out.Printf("%s: %s allowance names a sentence absent from the base findings: %s\n", key.path, key.rule, key.sentence)
		} else {
			out.Printf("%s: %s ceiling rose from %d to %d\n", key.path, key.rule, old[key], limits[key])
		}
	}
	return failures
}

func docsStyleKeys[V any](entries map[docsStyleKey]V) []docsStyleKey {
	return slices.SortedFunc(maps.Keys(entries), func(a, b docsStyleKey) int {
		if byPath := strings.Compare(a.path, b.path); byPath != 0 {
			return byPath
		}
		if byRule := strings.Compare(a.rule, b.rule); byRule != 0 {
			return byRule
		}
		return strings.Compare(a.sentence, b.sentence)
	})
}

func parseDocsStyleCounts(data []byte) (map[docsStyleKey]int, error) {
	if data == nil {
		return nil, cantRun("%s is missing", docsStyleFile)
	}
	counts := map[docsStyleKey]int{}
	for _, line := range nonEmpty(strings.Split(string(data), "\n")) {
		key, count, err := parseDocsStyleRow(line)
		if err != nil {
			return nil, err
		}
		if counts[key] > 0 {
			return nil, cantRun("repeated docs style row %q", line)
		}
		counts[key] = count
	}
	return counts, nil
}

func parseDocsStyleRow(line string) (docsStyleKey, int, error) {
	fields := strings.Split(line, "\t")
	if len(fields) != 3 || !strings.HasPrefix(fields[0], "docs/") {
		return docsStyleKey{}, 0, cantRun("invalid docs style count %q", line)
	}
	key := docsStyleKey{path: fields[0], rule: fields[1]}
	if key.rule == schemaSentenceRule {
		key.sentence = fields[2]
		if !strings.Contains(key.sentence, " ") {
			return docsStyleKey{}, 0, cantRun("expected exact sentence text in docs style row %q", line)
		}
		return key, 1, nil
	}
	count, err := strconv.Atoi(fields[2])
	if err != nil || count < 1 {
		return docsStyleKey{}, 0, cantRun("invalid docs style count %q", line)
	}
	return key, count, nil
}

func previousDocsStyleCounts(base string, limits map[docsStyleKey]int) (map[docsStyleKey]int, error) {
	if base == strings.Repeat("0", 40) {
		return nil, nil
	}
	repo, err := gitread.Open(".")
	if err != nil {
		return nil, err
	}
	commit, err := gitread.Commit(repo, base)
	if err != nil {
		return nil, err
	}
	raw, err := gitread.Blob(commit, docsStyleFile)
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	counts, err := parseDocsStyleCounts(raw)
	if err != nil {
		return nil, err
	}
	if err := creditOlderDocsStyleSentences(commit, limits, counts); err != nil {
		return nil, err
	}
	return counts, nil
}

func creditOlderDocsStyleSentences(commit *object.Commit, limits, counts map[docsStyleKey]int) error {
	// A sentence allowance can carry forward an exact finding on a base
	// that predates the sentence rule. Other rules use the recorded counts.
	scanned := map[string]bool{}
	for key := range limits {
		if key.rule != schemaSentenceRule || counts[key] != 0 || scanned[key.path] {
			continue
		}
		scanned[key.path] = true
		page, err := gitread.Blob(commit, key.path)
		if errors.Is(err, object.ErrFileNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		_, sentences := scanDocsStyle(page)
		for _, hit := range sentences {
			counts[docsStyleKey{key.path, schemaSentenceRule, hit.sentence}] = 1
		}
	}
	return nil
}

func scanDocsStyle(page []byte) (map[string][]int, []schemaSentenceHit) {
	source, skippedLines := docsBody(page)
	document := docsMarkdown.Parser().Parse(text.NewReader(source))
	found := map[string][]int{}
	scanDocsBlocks(document, source, skippedLines, found)
	if generatedSchemaPage(page) {
		return found, schemaSentenceLengths(document, source, skippedLines)
	}
	return found, nil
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
	prose := mappedDocsProse(node, source, skippedLines)
	for _, rule := range docsStyleRules {
		for _, match := range rule.rx.FindAllStringIndex(prose.text, -1) {
			matchLine := line
			if match[0] < len(prose.lines) {
				matchLine = prose.lines[match[0]]
			}
			found[rule.name] = append(found[rule.name], matchLine)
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

type docsProseText struct {
	text  string
	lines []int
}

func (p *docsProseText) write(text string, lines []int) {
	p.text += text
	p.lines = append(p.lines, lines...)
}

func (p *docsProseText) writeAtLine(text string, line int) {
	p.text += text
	for range len(text) {
		p.lines = append(p.lines, line)
	}
}

func docsProse(node ast.Node, source []byte) string {
	return mappedDocsProse(node, source, 0).text
}

func mappedDocsProse(node ast.Node, source []byte, skippedLines int) docsProseText {
	return mappedProse(node, source, skippedLines, false)
}

func mappedProse(node ast.Node, source []byte, skippedLines int, schema bool) docsProseText {
	var raw docsProseText
	line := skippedLines + 1
	if node.Type() == ast.TypeBlock && node.Lines().Len() > 0 {
		start := node.Lines().At(0).Start
		line += bytes.Count(source[:start], []byte{'\n'})
	}
	appendDocsProse(&raw, node, source, skippedLines, line, schema)

	var decoded docsProseText
	last := 0
	for _, match := range docsEntity.FindAllStringIndex(raw.text, -1) {
		decoded.write(raw.text[last:match[0]], raw.lines[last:match[0]])
		decoded.writeAtLine(html.UnescapeString(raw.text[match[0]:match[1]]), raw.lines[match[0]])
		last = match[1]
	}
	decoded.write(raw.text[last:], raw.lines[last:])

	var prose docsProseText
	for i := 0; i < len(decoded.text); {
		r, size := utf8.DecodeRuneInString(decoded.text[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		start := i
		for i < len(decoded.text) {
			r, size = utf8.DecodeRuneInString(decoded.text[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
		if prose.text != "" {
			prose.writeAtLine(" ", decoded.lines[start])
		}
		prose.write(decoded.text[start:i], decoded.lines[start:i])
	}
	return prose
}

func appendDocsProse(prose *docsProseText, node ast.Node, source []byte, skippedLines, line int, schema bool) {
	switch part := node.(type) {
	case *ast.CodeSpan:
		appendCodeSpan(prose, part, source, skippedLines, line, schema)
	case *ast.AutoLink:
		if schema {
			prose.writeAtLine(schemaLiteral(string(part.Label(source))), line)
		} else {
			prose.writeAtLine(" ", line)
		}
	case *ast.Image:
		prose.writeAtLine(" ", line)
	case *ast.RawHTML:
		if schema && schemaHTMLBreak.Match(part.Segments.Value(source)) {
			prose.writeAtLine(" ", line)
		}
	case *ast.Text:
		line = skippedLines + bytes.Count(source[:part.Segment.Start], []byte{'\n'}) + 1
		prose.writeAtLine(string(part.Segment.Value(source)), line)
		if part.SoftLineBreak() || part.HardLineBreak() {
			prose.writeAtLine(" ", line)
		}
	case *ast.String:
		prose.writeAtLine(string(part.Value), line)
	default:
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			appendDocsProse(prose, child, source, skippedLines, line, schema)
		}
	}
}

func appendCodeSpan(prose *docsProseText, span *ast.CodeSpan, source []byte, skippedLines, line int, schema bool) {
	if !schema {
		prose.writeAtLine(" ", line)
		return
	}
	var code strings.Builder
	for child := span.FirstChild(); child != nil; child = child.NextSibling() {
		codeText, ok := child.(*ast.Text)
		if !ok {
			continue
		}
		segment := codeText.Segment
		if child == span.FirstChild() {
			line = skippedLines + bytes.Count(source[:segment.Start], []byte{'\n'}) + 1
		}
		code.Write(segment.Value(source))
	}
	prose.writeAtLine(schemaLiteral("`"+strings.Join(strings.Fields(code.String()), " ")+"`"), line)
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
