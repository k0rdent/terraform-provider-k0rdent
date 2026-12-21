// Package golines counts physical Go code lines.
package golines

import (
	"go/scanner"
	"go/token"
	"strings"
)

// CountNonTest counts physical lines containing Go tokens, including raw strings.
func CountNonTest(name string, body []byte) int {
	if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return 0
	}
	f := token.NewFileSet().AddFile(name, -1, len(body))
	var scan scanner.Scanner
	scan.Init(f, body, nil, 0)
	last, total := 0, 0
	for {
		pos, kind, literal := scan.Scan()
		if kind == token.EOF {
			return total
		}
		if kind == token.SEMICOLON && literal == "\n" {
			continue
		}
		line := f.PositionFor(pos, false).Line
		if line > last {
			total++
			last = line
		}
		if kind == token.STRING && strings.HasPrefix(literal, "`") {
			extra := strings.Count(literal, "\n")
			last += extra
			total += extra
		}
	}
}
