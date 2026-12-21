package main

import (
	"bytes"
	"html"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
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

func printDocsStyleCounts(counts map[docsStyleKey]int, out *cliout.Writer) {
	for _, key := range docsStyleKeys(counts) {
		out.Printf("%s\t%s\t%d\n", key.path, key.rule, counts[key])
	}
}

func collectDocsStyle(root *os.Root) (map[docsStyleKey][]int, error) {
	paths, err := trackedPaths([]string{"docs"}, false)
	if err != nil {
		return nil, err
	}
	found := map[docsStyleKey][]int{}
	for _, path := range paths {
		if !strings.HasSuffix(path, ".md") {
			continue
		}
		page, err := content(root, path, false)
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
	if strings.ContainsAny(base, "\r\n\x00") {
		return nil, cantRun("invalid docs style base revision")
	}
	stat := exec.Command("git", "cat-file", "--batch-check")
	stat.Stdin = strings.NewReader(base + "^{commit}\n")
	entry, err := gitOutput(stat)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(entry))
	if len(fields) != 3 || fields[1] != "commit" {
		return nil, cantRun("docs style base does not resolve to a commit")
	}
	id, err := execpath.GitObjectID(fields[0])
	if err != nil {
		return nil, err
	}

	blob := id + ":" + docsStyleFile
	read := exec.Command("git", "cat-file", "--batch")
	read.Stdin = strings.NewReader(blob + "\n")
	output, err := gitOutput(read)
	if err != nil {
		return nil, err
	}
	header, data, _ := bytes.Cut(output, []byte("\n"))
	if string(header) == blob+" missing" {
		return nil, nil
	}
	raw, ok := bytes.CutSuffix(data, []byte("\n"))
	if !ok || !bytes.Contains(header, []byte(" blob ")) {
		return nil, cantRun("docs style baseline is not a Git blob")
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
	var raw docsProseText
	line := skippedLines + 1
	if node.Type() == ast.TypeBlock && node.Lines().Len() > 0 {
		start := node.Lines().At(0).Start
		line += bytes.Count(source[:start], []byte{'\n'})
	}
	appendDocsProse(&raw, node, source, skippedLines, line)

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

func appendDocsProse(prose *docsProseText, node ast.Node, source []byte, skippedLines, line int) {
	switch part := node.(type) {
	case *ast.CodeSpan, *ast.AutoLink, *ast.Image:
		prose.writeAtLine(" ", line)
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
			appendDocsProse(prose, child, source, skippedLines, line)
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
