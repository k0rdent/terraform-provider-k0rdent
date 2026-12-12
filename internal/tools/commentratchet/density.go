package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

type sourceLines struct{ code, comments int64 }

func (s sourceLines) density() *big.Rat { return new(big.Rat).SetFrac64(s.comments, s.code) }

var generatedGo = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.?\s*$`)

func densitySource(name string) bool {
	if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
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
	paths, err := gitOut(dir, nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", "*.go")
	if err != nil {
		return total, err
	}
	for name := range strings.SplitSeq(paths, "\x00") {
		if !densitySource(name) {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // Git lists files in the measured tree.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return total, err
		}
		if generatedGo.Match(body[:min(len(body), 4096)]) {
			continue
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

func readDensityBaseline(path string) (sourceLines, error) {
	body, err := os.ReadFile(path) //nolint:gosec // The selected comment density baseline.
	if err != nil {
		return sourceLines{}, err
	}
	fields := strings.Fields(string(body))
	if len(fields) != 2 {
		return sourceLines{}, fmt.Errorf("%s must list Go code lines and comment lines", path)
	}
	code, codeErr := strconv.ParseInt(fields[0], 10, 64)
	comments, commentErr := strconv.ParseInt(fields[1], 10, 64)
	if codeErr != nil || commentErr != nil || code <= 0 || comments < 0 {
		return sourceLines{}, fmt.Errorf("%s must list positive code lines and nonnegative comment lines", path)
	}
	return sourceLines{code, comments}, nil
}

func checkDensity(dir, baseline string, out *cliout.Writer) error {
	ceiling, err := readDensityBaseline(filepath.Join(dir, baseline))
	if err != nil {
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
	out.Printf("Go comments: %d over %d code lines, %s per 100\n", current.comments, current.code, percent)
	densityGrowth := current.density().Cmp(ceiling.density())
	commentGrowth := cmp.Compare(current.comments, ceiling.comments)
	if max(densityGrowth, commentGrowth) > 0 {
		return fmt.Errorf("%w: Go comment count or density exceeds the ceiling of %d over %d code lines", errGrew, ceiling.comments, ceiling.code)
	}
	return nil
}
