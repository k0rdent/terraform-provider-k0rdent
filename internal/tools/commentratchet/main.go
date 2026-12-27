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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func main() {
	os.Exit(run(os.Args[1:], ".", os.Stdout, os.Stderr))
}

var errGodoc = errors.New("SDK Godoc coverage is below 100%")

func run(args []string, dir string, stdout, stderr io.Writer) int {
	out, errOut := cliout.New(stdout), cliout.New(stderr)
	err := ratchet(args, dir, out, errOut)
	if err == nil {
		err = errors.Join(out.Err(), errOut.Err())
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errGodoc):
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
	baseline := flags.String("baseline", "", "per-file comment-line reference")
	density := flags.String("density-baseline", "", "report the provider comment ratio against this reference")
	sdkGodoc := flags.Bool("sdk-godoc", false, "require docs on every exported handwritten SDK declaration")
	sdkBaseline := flags.String("sdk-baseline", "", "report the SDK non-doc comment count against this reference")
	base := flags.String("base", "refs/remotes/origin/main", "the branch whose merge base with HEAD renames are found from")
	write := flags.Bool("write", false, "replace the baseline with the current counts")
	if err := flags.Parse(args); err != nil {
		return err
	}
	baseRequired := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "base" {
			baseRequired = true
		}
	})
	modes := 0
	for _, selected := range []bool{*density != "", *sdkGodoc, *sdkBaseline != ""} {
		if selected {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("select one comment report or the SDK Godoc check")
	}
	if *write && (*density != "" || *sdkGodoc || *sdkBaseline != "") {
		return errors.New("-write only updates the per-file comment reference")
	}
	switch {
	case *density != "":
		return checkDensity(dir, *density, *base, baseRequired, stdout, stderr)
	case *sdkGodoc:
		return checkSDKGodoc(dir, stdout, stderr)
	case *sdkBaseline != "":
		return checkSDKComments(dir, *sdkBaseline, stdout, stderr)
	case *baseline != "":
		return fileRatchet(dir, *baseline, *base, baseRequired, *write, stdout, stderr)
	default:
		return errors.New("select a comment report with an explicit baseline or use -sdk-godoc")
	}
}

func baselinePath(dir, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, name)
}

func fileRatchet(dir, baseline, base string, baseRequired, write bool, stdout, stderr *cliout.Writer) error {
	path := baselinePath(dir, baseline)
	if write {
		current, err := currentCounts(dir)
		if err != nil {
			return err
		}
		if err := writeBaseline(path, current); err != nil {
			return err
		}
		stdout.Printf("wrote a baseline of %d lines in %d files\n", total(current), len(current))
		return nil
	}
	return reportFileComments(dir, path, base, baseRequired, stdout, stderr)
}

func reportFileComments(dir, path, base string, baseRequired bool, stdout, stderr *cliout.Writer) error {
	recorded, err := readBaseline(path)
	if err != nil {
		return fmt.Errorf("read the baseline: %w", err)
	}
	baseRecorded := map[string]int(nil)
	raw, ok, err := baseRevisionFile(dir, base, path, baseRequired)
	if err != nil {
		return err
	}
	if ok {
		baseRecorded, err = parseBaseline(path+" at "+base, raw)
		if err != nil {
			return fmt.Errorf("read the base baseline: %w", err)
		}
	}
	files, err := sourceFiles(dir)
	if err != nil {
		return err
	}
	current := make(map[string]int, len(files))
	for _, name := range files {
		current[name] = 0
	}
	moved := map[string]string{}
	if renameable(recorded, current) || renameable(baseRecorded, current) {
		if moved, err = renames(dir, base); err != nil {
			return fmt.Errorf("find renamed files: %w", err)
		}
	}
	warnFileReferences(recorded, baseRecorded, current, moved, stderr)
	for _, name := range union(recorded, nil) {
		now := ceilingPath(name, recorded, current, moved)
		if now == "" {
			continue
		}
		current[now], err = countFile(filepath.Join(dir, now))
		if err != nil {
			return fmt.Errorf("parse %s: %w", now, err)
		}
	}
	reportFileCounts(recorded, current, moved, stdout, stderr)
	return nil
}

func noBaseRevision() ([]byte, bool, error) { return nil, false, nil }

func baseRevisionFile(dir, base, path string, required bool) ([]byte, bool, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, false, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, false, err
	}
	rel, err := filepath.Rel(dir, path)
	inTree := err == nil && filepath.IsLocal(rel)
	if !required && !inTree {
		return noBaseRevision()
	}
	mergeBase, err := commentMergeBase(dir, base)
	if err != nil {
		if !required {
			return noBaseRevision()
		}
		return nil, false, fmt.Errorf("find the merge base with %q: %w", base, err)
	}
	if !inTree {
		return noBaseRevision()
	}
	// #nosec G204 -- commentMergeBase checks the full hex object ID and the baseline is relative to the checkout. cat-file receives one blob operand after -- and Git is pinned.
	raw, err := gitOut(dir, nil, exec.Command("git", "cat-file", "blob", "--", mergeBase+":"+filepath.ToSlash(rel)))
	if err != nil {
		if required {
			return nil, false, fmt.Errorf("read the base baseline: %w", err)
		}
		return noBaseRevision()
	}
	return []byte(raw), true, nil
}

func warnFileReferences(recorded, base, current map[string]int, moved map[string]string, stderr *cliout.Writer) {
	for _, old := range union(base, nil) {
		name := old
		if _, ok := recorded[name]; !ok {
			if renamed := moved[old]; renamed != "" {
				name = renamed
			}
		}
		previous, proposed := base[old], recorded[name]
		var rename string
		if name != old {
			rename = " (renamed from " + old + ")"
		}
		if _, ok := recorded[name]; !ok {
			if _, exists := current[name]; exists {
				stderr.Printf("warning: %s has no ceiling, base had %d%s (info only)\n", name, previous, rename)
			}
		} else if proposed > previous {
			stderr.Printf("warning: %s ceiling rose from %d to %d%s (info only)\n", name, previous, proposed, rename)
		}
	}
}

func reportFileCounts(recorded, current map[string]int, moved map[string]string, stdout, stderr *cliout.Writer) {
	var measured, reference, files int
	for _, name := range union(recorded, nil) {
		now := ceilingPath(name, recorded, current, moved)
		if now == "" {
			continue
		}
		ceiling, count := recorded[name], current[now]
		measured += count
		reference += ceiling
		files++
		if count > ceiling {
			var rename string
			if now != name {
				rename = " (renamed from " + name + ")"
			}
			stderr.Printf("warning: %s: measured %d comment lines, recorded %d%s (info only)\n", now, count, ceiling, rename)
		}
	}
	stdout.Printf("Provider per-file comments: %d lines, recorded %d across %d files\n", measured, reference, files)
}

func ceilingPath(name string, recorded, current map[string]int, moved map[string]string) string {
	if _, exists := current[name]; exists {
		return name
	}
	to := moved[name]
	if _, listed := recorded[to]; listed {
		return ""
	}
	return to
}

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

const goPathspec = "*.go"

const sdkRoot = "internal/k0rdent/"

func hasFileCeiling(name string) bool {
	return !strings.HasPrefix(name, sdkRoot)
}

func renames(dir, base string) (_ map[string]string, err error) {
	mergeBase, err := commentMergeBase(dir, base)
	if err != nil {
		return nil, fmt.Errorf("the merge base with %s: %w", base, err)
	}
	tmp, err := os.MkdirTemp("", "commentratchet")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err = gitOut(dir, env, exec.Command("git", "add", "-A", "--", goPathspec)); err != nil {
		return nil, err
	}
	// #nosec G204 -- commentMergeBase checks the full hex object ID. The temporary index uses fixed diff flags and a constant Go pathspec after --. Git is pinned.
	out, err := gitOut(dir, env, exec.Command("git", "diff", "--cached", "--no-ext-diff", "-M", "--name-status", "--diff-filter=R", "-z", mergeBase, "--", goPathspec))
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
		from, to := fields[i+1], fields[i+2]
		if hasFileCeiling(from) && hasFileCeiling(to) {
			moved[from] = to
		}
	}
	return moved, nil
}

func gitEnvironment(extra []string) []string {
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name != "GIT_DIR" && name != "GIT_WORK_TREE" && name != "GIT_INDEX_FILE" {
			env = append(env, entry)
		}
	}
	return append(env, extra...)
}

func commentMergeBase(dir, base string) (string, error) {
	// #nosec G204 -- Only the base revision varies and it follows -- with the fixed HEAD operand. gitOut checks the operation and pins the selected absolute regular file.
	raw, err := gitOut(dir, nil, exec.Command("git", "merge-base", "--", "HEAD", base))
	if err != nil {
		return "", err
	}
	return execpath.GitObjectID(raw)
}

func gitOut(dir string, env []string, cmd *exec.Cmd) (string, error) {
	if err := execpath.CheckGitOperation(cmd.Args[1:]); err != nil {
		return "", err
	}
	if err := execpath.Pin(cmd); err != nil {
		return "", err
	}
	cmd.Dir = dir
	cmd.Env = gitEnvironment(env)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", cmd.Args[1], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func sourceFiles(dir string) ([]string, error) {
	files, err := goSourceFiles(dir)
	if err != nil {
		return nil, err
	}
	provider := files[:0]
	for _, name := range files {
		if hasFileCeiling(name) {
			provider = append(provider, name)
		}
	}
	return provider, nil
}

func goSourceFiles(dir string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", goPathspec)
	cmd.Dir = dir
	cmd.Env = gitEnvironment(nil)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list the Go files: %w", err)
	}
	var files []string
	for _, name := range strings.Split(string(out), "\x00") {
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
	body, err := cliout.ReadSelectedFile(path)
	if err != nil {
		return nil, err
	}
	return parseBaseline(path, body)
}

func parseBaseline(path string, body []byte) (map[string]int, error) {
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
		if strings.ContainsAny(name, "\t\n") {
			return fmt.Errorf("the baseline cannot represent path %q: tabs and newlines are reserved", name)
		}
		fmt.Fprintf(&out, "%s\t%d\n", name, counts[name])
	}
	return os.WriteFile(path, []byte(out.String()), 0o600)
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

type godocSymbol struct {
	path       string
	line       int
	kind       string
	name       string
	documented bool
}

func checkSDKGodoc(dir string, stdout, stderr *cliout.Writer) error {
	files, err := goSourceFiles(dir)
	if err != nil {
		return err
	}
	var symbols []godocSymbol
	for _, name := range files {
		if !strings.HasPrefix(name, sdkRoot) || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", name, err)
		}
		if ast.IsGenerated(file) {
			continue
		}
		for _, declaration := range file.Decls {
			symbols = append(symbols, exportedGodocSymbols(name, set, declaration)...)
		}
	}
	if len(symbols) == 0 {
		return errors.New("counted no exported handwritten SDK symbols")
	}
	documented := 0
	var missing []godocSymbol
	for _, symbol := range symbols {
		if symbol.documented {
			documented++
		} else {
			missing = append(missing, symbol)
		}
	}
	coverage := 100 * float64(documented) / float64(len(symbols))
	stdout.Printf("SDK Godoc coverage: %d of %d exported symbols documented, %.2f%%\n", documented, len(symbols), coverage)
	for _, symbol := range missing {
		stderr.Printf("%s:%d: exported %s %s has no doc comment\n", symbol.path, symbol.line, symbol.kind, symbol.name)
	}
	if len(missing) > 0 {
		return errGodoc
	}
	return nil
}

func exportedGodocSymbols(path string, set *token.FileSet, declaration ast.Decl) []godocSymbol {
	var symbols []godocSymbol
	add := func(kind string, name *ast.Ident, doc *ast.CommentGroup) {
		if name == nil || !name.IsExported() {
			return
		}
		symbols = append(symbols, godocSymbol{
			path:       path,
			line:       set.Position(name.Pos()).Line,
			kind:       kind,
			name:       name.Name,
			documented: doc != nil,
		})
	}
	switch d := declaration.(type) {
	case *ast.FuncDecl:
		kind := "func"
		if d.Recv != nil {
			kind = "method"
		}
		add(kind, d.Name, d.Doc)
	case *ast.GenDecl:
		if d.Tok != token.TYPE && d.Tok != token.CONST && d.Tok != token.VAR {
			return nil
		}
		for _, specification := range d.Specs {
			switch s := specification.(type) {
			case *ast.TypeSpec:
				add("type", s.Name, firstDoc(s.Doc, d.Doc))
			case *ast.ValueSpec:
				for _, name := range s.Names {
					add(d.Tok.String(), name, firstDoc(s.Doc, d.Doc))
				}
			}
		}
	}
	return symbols
}

func firstDoc(specification, declaration *ast.CommentGroup) *ast.CommentGroup {
	if specification != nil {
		return specification
	}
	return declaration
}

func checkSDKComments(dir, baseline string, stdout, stderr *cliout.Writer) error {
	baselines, err := readAggregateBaselines(os.DirFS(dir), baseline)
	if err != nil {
		return err
	}
	current, err := sdkCommentCount(dir)
	if err != nil {
		return err
	}
	stdout.Printf("SDK non-doc comments: %d lines, recorded %d\n", current, baselines.sdk)
	if current > baselines.sdk {
		stderr.Printf("warning: SDK non-doc comments: measured %d lines, recorded %d (info only)\n", current, baselines.sdk)
	}
	return nil
}

func sdkCommentCount(dir string) (int, error) {
	files, err := goSourceFiles(dir)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, name := range files {
		if !strings.HasPrefix(name, sdkRoot) {
			continue
		}
		count, err := countSDKFile(filepath.Join(dir, name))
		if err != nil {
			return 0, fmt.Errorf("parse %s: %w", name, err)
		}
		total += count
	}
	return total, nil
}

func countSDKFile(path string) (int, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return 0, err
	}
	docs := sdkTopLevelDocs(file)
	count := 0
	for _, group := range file.Comments {
		if docs[group] {
			continue
		}
		for _, comment := range group.List {
			count += strings.Count(comment.Text, "\n") + 1
		}
	}
	return count, nil
}

func sdkTopLevelDocs(file *ast.File) map[*ast.CommentGroup]bool {
	docs := map[*ast.CommentGroup]bool{}
	add := func(group *ast.CommentGroup) {
		if group != nil {
			docs[group] = true
		}
	}
	add(file.Doc)
	for _, declaration := range file.Decls {
		switch d := declaration.(type) {
		case *ast.FuncDecl:
			add(d.Doc)
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			add(d.Doc)
			for _, specification := range d.Specs {
				switch s := specification.(type) {
				case *ast.TypeSpec:
					add(s.Doc)
				case *ast.ValueSpec:
					add(s.Doc)
				}
			}
		}
	}
	return docs
}
