package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

type sourceLines struct{ code, comments int64 }

func (s sourceLines) density() *big.Rat { return new(big.Rat).SetFrac64(s.comments, s.code) }

func densitySource(name string) bool {
	if strings.HasPrefix(name, sdkRoot) || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return false
	}
	parts := strings.Split(name, "/")
	for _, part := range parts[:len(parts)-1] {
		if strings.HasPrefix(part, ".") || part == "vendor" || part == "testdata" || part == "node_modules" {
			return false
		}
	}
	return true
}

func countSourceLines(name string, body []byte) (sourceLines, error) {
	var count sourceLines
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, body, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return count, err
	}
	code := bytes.Clone(body)
	for _, group := range file.Comments {
		for _, comment := range group.List {
			start := set.PositionFor(comment.Slash, false).Offset
			maskComment(code[start:], body[start:])
		}
	}
	for line := range bytes.SplitSeq(body, []byte{'\n'}) {
		if len(bytes.TrimSpace(code[:len(line)])) > 0 {
			count.code++
		} else if len(bytes.TrimSpace(line)) > 0 {
			count.comments++
		}
		code = code[min(len(code), len(line)+1):]
	}
	return count, nil
}

// Use the source bytes for the span, since go/parser strips carriage returns
// from a comment's Text. Preserve line breaks in multiline comments.
func maskComment(code, source []byte) {
	end := len(source)
	if bytes.HasPrefix(source, []byte("//")) {
		if newline := bytes.IndexByte(source, '\n'); newline >= 0 {
			end = newline
		}
	} else {
		end = bytes.Index(source[2:], []byte("*/")) + 4
	}
	for i := range end {
		if code[i] != '\n' {
			code[i] = ' '
		}
	}
}

func sourceDensity(dir string) (sourceLines, error) {
	var total sourceLines
	paths, err := gitOut(dir, nil, exec.Command("git", "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", goPathspec))
	if err != nil {
		return total, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return total, err
	}
	defer root.Close()
	for name := range strings.SplitSeq(paths, "\x00") {
		if !densitySource(name) {
			continue
		}
		body, err := root.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return total, err
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, body, parser.PackageClauseOnly|parser.ParseComments)
		if file != nil && ast.IsGenerated(file) {
			continue
		}
		if err != nil {
			return total, err
		}
		lines, err := countSourceLines(name, body)
		if err != nil {
			return total, err
		}
		total.code += lines.code
		total.comments += lines.comments
	}
	return total, nil
}

type aggregateBaselines struct {
	provider sourceLines
	sdk      int
}

func readAggregateBaselines(root fs.FS, path string) (aggregateBaselines, error) {
	var baselines aggregateBaselines
	if !fs.ValidPath(path) {
		return baselines, fmt.Errorf("%s must be a relative path inside the measured tree", path)
	}
	body, err := fs.ReadFile(root, path)
	if err != nil {
		return baselines, err
	}
	return parseAggregateBaselines(path, body)
}

func parseAggregateBaselines(path string, body []byte) (aggregateBaselines, error) {
	var baselines aggregateBaselines
	seen := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for line := 1; scanner.Scan(); line++ {
		fields := strings.Split(scanner.Text(), "\t")
		if len(fields) < 2 || fields[0] == "" {
			return baselines, fmt.Errorf("%s:%d: want a key and tab-separated counts", path, line)
		}
		key := fields[0]
		if seen[key] {
			return baselines, fmt.Errorf("%s:%d: %s is listed twice", path, line, key)
		}
		seen[key] = true
		switch key {
		case "provider":
			var err error
			baselines.provider, err = parseProviderBaseline(path, line, fields)
			if err != nil {
				return baselines, err
			}
		case "sdk":
			if len(fields) != 2 {
				return baselines, fmt.Errorf("%s:%d: sdk must list one nonnegative comment-line count", path, line)
			}
			count, err := strconv.Atoi(fields[1])
			if err != nil || count < 0 {
				return baselines, fmt.Errorf("%s:%d: sdk must list one nonnegative comment-line count", path, line)
			}
			baselines.sdk = count
		default:
			return baselines, fmt.Errorf("%s:%d: unknown aggregate baseline %q", path, line, key)
		}
	}
	if err := scanner.Err(); err != nil {
		return baselines, err
	}
	if !seen["provider"] || !seen["sdk"] {
		return baselines, fmt.Errorf("%s must list provider and sdk rows", path)
	}
	return baselines, nil
}

func parseProviderBaseline(path string, line int, fields []string) (sourceLines, error) {
	if len(fields) != 3 {
		return sourceLines{}, fmt.Errorf("%s:%d: provider must list Go code lines and comment lines", path, line)
	}
	code, codeErr := strconv.ParseInt(fields[1], 10, 64)
	comments, commentErr := strconv.ParseInt(fields[2], 10, 64)
	if codeErr != nil || commentErr != nil || code <= 0 || comments < 0 {
		return sourceLines{}, fmt.Errorf("%s:%d: provider must list positive code lines and nonnegative comment lines", path, line)
	}
	return sourceLines{code, comments}, nil
}

func readDensityBaseline(dir, path string) (sourceLines, error) {
	if filepath.IsAbs(path) {
		dir, path = filepath.Dir(path), filepath.Base(path)
	}
	baselines, err := readAggregateBaselines(os.DirFS(dir), path)
	return baselines.provider, err
}

func checkDensity(dir, baseline, base string, baseRequired bool, stdout, stderr *cliout.Writer) error {
	ceiling, err := readDensityBaseline(dir, baseline)
	if err != nil {
		return err
	}
	if err = warnDensityReference(dir, baseline, base, baseRequired, ceiling, stderr); err != nil {
		return err
	}
	current, err := sourceDensity(dir)
	if err != nil {
		return err
	}
	if current.code == 0 {
		return errors.New("counted no non-test Go code")
	}
	percent := new(big.Rat).Mul(current.density(), big.NewRat(100, 1)).FloatString(6)
	stdout.Printf("Go comments: %d over %d code lines, %s per 100\n", current.comments, current.code, percent)
	stdout.Printf("Provider comment reference: %d over %d code lines\n", ceiling.comments, ceiling.code)
	if current.comments > ceiling.comments || current.density().Cmp(ceiling.density()) > 0 {
		stderr.Printf("warning: provider comment count or density: measured %d over %d code lines, recorded %d over %d code lines (info only)\n",
			current.comments, current.code, ceiling.comments, ceiling.code)
	}
	return nil
}

func warnDensityReference(dir, baseline, base string, baseRequired bool, current sourceLines, stderr *cliout.Writer) error {
	path := baselinePath(dir, baseline)
	raw, ok, err := baseRevisionFile(dir, base, path, baseRequired)
	if err != nil || !ok {
		return err
	}
	before, err := parseProviderReference(path+" at "+base, raw)
	if err != nil {
		return err
	}
	if current.comments > before.comments || current.density().Cmp(before.density()) > 0 {
		stderr.Printf("warning: density ceiling rose from %d over %d code lines to %d over %d code lines (info only)\n",
			before.comments, before.code, current.comments, current.code)
	}
	return nil
}

func parseProviderReference(path string, raw []byte) (sourceLines, error) {
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		baselines, err := parseAggregateBaselines(path, raw)
		return baselines.provider, err
	}
	code, codeErr := strconv.ParseInt(fields[0], 10, 64)
	comments, commentErr := strconv.ParseInt(fields[1], 10, 64)
	if codeErr != nil || commentErr != nil || code <= 0 || comments < 0 {
		return sourceLines{}, fmt.Errorf("%s must list positive code lines and nonnegative comment lines", path)
	}
	return sourceLines{code, comments}, nil
}
