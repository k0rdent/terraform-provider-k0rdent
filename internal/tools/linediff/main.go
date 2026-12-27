// linediff compares two text files and prints a unified diff when they differ.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: linediff OLD NEW")
		os.Exit(2)
	}
	code, err := compare(os.Stdout, os.Args[1], os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}

func compare(out io.Writer, oldName, newName string) (int, error) {
	oldText, err := readFile(oldName)
	if err != nil {
		return 2, err
	}
	newText, err := readFile(newName)
	if err != nil {
		return 2, err
	}
	if bytes.Equal(oldText, newText) {
		return 0, nil
	}
	err = difflib.WriteUnifiedDiff(out, difflib.UnifiedDiff{
		A:        diffLines(oldText),
		B:        diffLines(newText),
		FromFile: oldName, ToFile: newName, Context: 3,
	})
	if err != nil {
		return 2, err
	}
	return 1, nil
}

func diffLines(text []byte) []string {
	lines := strings.SplitAfter(string(text), "\n")
	last := len(lines) - 1
	if lines[last] == "" {
		return lines[:last]
	}
	lines[last] += "\n\\ No newline at end of file\n"
	return lines
}

func readFile(name string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(name))
}
