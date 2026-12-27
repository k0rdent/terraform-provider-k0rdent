// Command commentratchet holds the Go files listed in ci/comment-lines.tsv at
// or below their comment-line ceilings, and lowers a ceiling when a file's
// count drops. docs/adr/0012-repository-quality-gates.md says why.
//
// It counts comment lines in the tracked and untracked, not-ignored Go files
// outside internal/k0rdent, the generated client. Two kinds don't count:
//
//   - Doc comments. That's the group go/ast attaches as Doc to a FuncDecl,
//     GenDecl, TypeSpec, ValueSpec, Field or ImportSpec outside a function
//     body, and the package doc. Go expects them on exported names, so a
//     ceiling must never stop someone documenting a new one. Review
//     catches a doc comment that only restates the code.
//   - Directives: `//go:`, `//nolint:`, `//line `, `// +build `, `//export `,
//     `//extern ` and the generated-code marker. The compiler, cgo, gccgo
//     and the linters read them, so they're machine input, not prose, and
//     deleting one changes a build or a lint. The reason after a `//nolint:`
//     list is part of the same comment and doesn't count either. One
//     without a list does count. The request-rule test refuses that form
//     outside tests, so it isn't a directive this repository uses.
//
// Every other comment line counts: those inside function bodies, including
// one above a local declaration, trailing line comments, and loose groups
// between declarations.
//
// Only listed files are checked. A file that isn't listed has no ceiling, and
// the tool never adds one, so the list only loses rows or lowers numbers. A
// listed file that's gone loses its row, unless git sees it renamed. Then its
// ceiling moves to the new path. Renames come from git's own detection
// between the merge base of HEAD and -base and the worktree as it is:
//
//	git merge-base HEAD origin/main
//	GIT_INDEX_FILE=<temp> git add -A -- '*.go'
//	git diff --cached -M --name-status <merge base> -- '*.go'
//
// The throwaway index holds every Go file in the worktree, so a rename is seen
// whether it's committed, staged or a plain mv. The merge base covers every
// commit on the branch, locally and in CI, where the checkout fetches the full
// history so origin/main is there. Git only runs when a listed file is gone
// and an unlisted one exists, the one case where a rename could be hiding.
//
// Usage, from the repository root:
//
//	go run ./internal/tools/commentratchet [-baseline FILE] [-base REF]
//	    fail when any listed file grew past its ceiling, and write nothing.
//	    Otherwise rewrite FILE with the lower counts, the renamed paths and
//	    without the deleted files. CI fails when that rewrite isn't committed.
//	go run ./internal/tools/commentratchet -write [-baseline FILE]
//	    replace FILE with the current counts of every file. Only for the
//	    first baseline: it accepts growth and lists new files.
//
// Exits 0 when no listed file grew, 1 when one did, 2 when it can't run.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func main() {
	os.Exit(run(os.Args[1:], ".", os.Stdout, os.Stderr))
}

// errGrew is the one failure that exits 1.
var errGrew = errors.New("comment lines grew past the baseline")

func run(args []string, dir string, stdout, stderr io.Writer) int {
	out, errOut := cliout.New(stdout), cliout.New(stderr)
	err := ratchet(args, dir, out, errOut)
	if err == nil {
		err = errors.Join(out.Err(), errOut.Err())
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errGrew):
		errOut.Println("comment-ratchet:", err)
		return 1
	default:
		errOut.Println("comment-ratchet:", err)
		return 2
	}
}

func ratchet(args []string, dir string, stdout, stderr *cliout.Writer) error {
	flags := flag.NewFlagSet("commentratchet", flag.ContinueOnError)
	flags.SetOutput(stderr)
	baseline := flags.String("baseline", "ci/comment-lines.tsv", "per-file comment-line ceilings")
	base := flags.String("base", "origin/main", "the branch whose merge base with HEAD renames are found from")
	write := flags.Bool("write", false, "replace the baseline with the current counts")
	if err := flags.Parse(args); err != nil {
		return err
	}
	path := filepath.Join(dir, *baseline)
	current, err := currentCounts(dir)
	if err != nil {
		return err
	}
	if *write {
		if err = writeBaseline(path, current); err != nil {
			return err
		}
		stdout.Printf("wrote a baseline of %d lines in %d files\n", total(current), len(current))
		return nil
	}
	recorded, err := readBaseline(path)
	if err != nil {
		return fmt.Errorf("read the baseline: %w", err)
	}
	moved := map[string]string{}
	if renameable(recorded, current) {
		if moved, err = renames(dir, *base); err != nil {
			return fmt.Errorf("find renamed files: %w", err)
		}
	}
	next := make(map[string]int, len(recorded))
	grew := false
	for _, name := range union(recorded, nil) {
		now := name
		if _, ok := current[name]; !ok {
			to, renamed := moved[name]
			if _, listed := recorded[to]; !renamed || listed {
				continue
			}
			now = to
		}
		ceiling, count := recorded[name], current[now]
		if count > ceiling {
			if now != name {
				stderr.Printf("%s: %d comment lines, ceiling %d (renamed from %s)\n", now, count, ceiling, name)
			} else {
				stderr.Printf("%s: %d comment lines, ceiling %d\n", now, count, ceiling)
			}
			grew = true
		}
		next[now] = count
	}
	if grew {
		return errGrew
	}
	if !same(next, recorded) {
		if err = writeBaseline(path, next); err != nil {
			return fmt.Errorf("lower the baseline: %w", err)
		}
		stdout.Printf("comment baseline moved from %d lines in %d files to %d in %d. Commit %s\n", total(recorded), len(recorded), total(next), len(next), *baseline)
		return nil
	}
	stdout.Printf("comment baseline holds at %d lines in %d files\n", total(next), len(next))
	return nil
}

// renameable reports whether a listed file is gone and an unlisted one exists.
func renameable(recorded, current map[string]int) bool {
	gone, unlisted := false, false
	for name := range recorded {
		if _, ok := current[name]; !ok {
			gone = true
		}
	}
	for name := range current {
		if _, ok := recorded[name]; !ok {
			unlisted = true
		}
	}
	return gone && unlisted
}

var goFiles = []string{"--", "*.go", ":(exclude)internal/k0rdent/**"}

// renames maps each Go file git sees renamed since the merge base of HEAD
// and base to its new path.
func renames(dir, base string) (_ map[string]string, err error) {
	mergeBase, err := gitOut(dir, nil, "merge-base", "HEAD", base)
	if err != nil {
		return nil, fmt.Errorf("the merge base with %s: %w", base, err)
	}
	tmp, err := os.MkdirTemp("", "commentratchet")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err = gitOut(dir, env, append([]string{"add", "-A"}, goFiles...)...); err != nil {
		return nil, err
	}
	out, err := gitOut(dir, env, append([]string{"diff", "--cached", "-M", "--name-status", "--diff-filter=R", "-z", strings.TrimSpace(mergeBase)}, goFiles...)...)
	if err != nil {
		return nil, err
	}
	// -z prints each rename as R<score>, the old path and the new path.
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	moved := map[string]string{}
	for i := 0; i+2 < len(fields); i += 3 {
		if !strings.HasPrefix(fields[i], "R") {
			return nil, fmt.Errorf("unexpected git diff status %q", fields[i])
		}
		moved[fields[i+1]] = fields[i+2]
	}
	return moved, nil
}

func gitOut(dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func same(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for name, n := range a {
		if m, ok := b[name]; !ok || m != n {
			return false
		}
	}
	return true
}

func sourceFiles(dir string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "--cached", "--others", "--exclude-standard", "--", "*.go", ":(exclude)internal/k0rdent/**")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list the Go files: %w", err)
	}
	var files []string
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if name == "" {
			continue
		}
		// A tracked file deleted in the worktree is gone, not empty.
		if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		files = append(files, name)
	}
	return files, nil
}

func directive(text string) bool {
	if strings.HasPrefix(text, "/*") {
		return false
	}
	for _, prefix := range []string{"//go:", "//nolint:", "//line ", "//extern ", "//export ", "// +build "} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return strings.Contains(text, "Code generated") && strings.Contains(text, "DO NOT EDIT")
}

func countFile(path string) (int, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
	if err != nil {
		return 0, err
	}
	docs := docComments(file)
	n := 0
	for _, group := range file.Comments {
		if docs[group] {
			continue
		}
		for _, c := range group.List {
			if !directive(c.Text) {
				n += strings.Count(c.Text, "\n") + 1
			}
		}
	}
	return n, nil
}

// docComments returns the package doc and the Doc group of every declaration,
// spec and field outside a function body. Inside a body, a comment above a
// local declaration is a line comment like any other.
func docComments(file *ast.File) map[*ast.CommentGroup]bool {
	docs := map[*ast.CommentGroup]bool{}
	add := func(group *ast.CommentGroup) {
		if group != nil {
			docs[group] = true
		}
	}
	add(file.Doc)
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BlockStmt:
			return false
		case *ast.FuncDecl:
			add(n.Doc)
		case *ast.GenDecl:
			add(n.Doc)
		case *ast.TypeSpec:
			add(n.Doc)
		case *ast.ValueSpec:
			add(n.Doc)
		case *ast.Field:
			add(n.Doc)
		case *ast.ImportSpec:
			add(n.Doc)
		}
		return true
	})
	return docs
}

func currentCounts(dir string) (map[string]int, error) {
	files, err := sourceFiles(dir)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(files))
	for _, name := range files {
		n, err := countFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		counts[name] = n
	}
	return counts, nil
}

func readBaseline(path string) (map[string]int, error) {
	body, err := os.ReadFile(path) //nolint:gosec // the baseline the caller named
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for line := 1; scanner.Scan(); line++ {
		fields := strings.Split(scanner.Text(), "\t")
		if len(fields) != 2 || fields[0] == "" {
			return nil, fmt.Errorf("%s:%d: want a file, a tab and a count", path, line)
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s:%d: %q isn't a count", path, line, fields[1])
		}
		if _, dup := counts[fields[0]]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed twice", path, line, fields[0])
		}
		counts[fields[0]] = n
	}
	return counts, scanner.Err()
}

func writeBaseline(path string, counts map[string]int) error {
	var out strings.Builder
	for _, name := range union(counts, nil) {
		fmt.Fprintf(&out, "%s\t%d\n", name, counts[name])
	}
	return os.WriteFile(path, []byte(out.String()), 0o644) //nolint:gosec // a tracked text file
}

func union(a, b map[string]int) []string {
	seen := make(map[string]bool, len(a)+len(b))
	for name := range a {
		seen[name] = true
	}
	for name := range b {
		seen[name] = true
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func total(counts map[string]int) int {
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}
