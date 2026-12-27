package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func checkCodeSize(ctx context.Context, out io.Writer, dir, baseline, baseRef string, result report) error {
	if result.Managed == 0 {
		return errors.New("code-size ratchet requires managed-resource documentation")
	}
	headTree := os.DirFS(dir)
	head, err := loadSizeSnapshot(headTree, baseline, result, false)
	if err != nil {
		return err
	}
	if printErr := printCodeSize(out, result, head.recorded); printErr != nil {
		return printErr
	}
	if baseRef == "" {
		return printSizeFindings(out, sizeFindings(head, nil, false))
	}
	head.graph, err = loadGraphCensus(headTree, result.reached)
	if err != nil {
		return err
	}
	return compareCodeSize(ctx, out, dir, baseline, baseRef, headTree, head)
}

func compareCodeSize(ctx context.Context, out io.Writer, dir, baseline, baseRef string, headTree fs.FS, head sizeSnapshot) error {
	baseSHA, err := comparisonBase(ctx, dir, baseRef)
	if err != nil {
		return err
	}
	baseDir, err := os.MkdirTemp("", "providerlines-base-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(baseDir) }()
	if archiveErr := archiveBase(ctx, dir, baseSHA, baseDir); archiveErr != nil {
		return archiveErr
	}
	base, err := measureBase(ctx, baseDir, baseline)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(out, "\nMerge base `%s` measured %s weighted CRUD lines, %s SDK client lines and %s SDK fake lines.\n",
		baseSHA, formatSize(weightedCRUD, base.actual[weightedCRUD]), formatSize(clientLines, base.actual[clientLines]),
		formatSize(fakeLines, base.actual[fakeLines])); err != nil {
		return err
	}
	head.tests, err = testInventory(headTree)
	if err != nil {
		return err
	}
	goldens, err := lifecycleGoldensChanged(ctx, dir, baseSHA)
	if err != nil {
		return err
	}
	exact, err := compareRewrite(os.DirFS(baseDir), headTree)
	if err != nil {
		return err
	}
	findings := sizeFindings(head, &base, goldens)
	return printSizeFindings(out, append(findings, exact.findings()...))
}

func comparisonBase(ctx context.Context, dir, baseRef string) (string, error) {
	// #nosec G204 -- gitBytes checks the operation and pins the selected Git path to an absolute regular file. Git must resolve the single revision operand after --end-of-options to a commit.
	ref, err := gitBytes(dir, exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--end-of-options", baseRef+"^{commit}"))
	if err != nil {
		return "", err
	}
	id, err := execpath.GitObjectID(string(ref))
	if err != nil {
		return "", err
	}
	// #nosec G204 -- The resolved base is checked as a full hex object ID and follows -- with HEAD. gitBytes checks the operation and pins the selected Git path to an absolute regular file.
	common, err := gitBytes(dir, exec.CommandContext(ctx, "git", "merge-base", "--", "HEAD", id))
	if err != nil {
		return "", err
	}
	return execpath.GitObjectID(string(common))
}

func measureBase(ctx context.Context, dir, baseline string) (sizeSnapshot, error) {
	result, err := measureRepository(ctx, dir)
	if err != nil {
		return sizeSnapshot{}, err
	}
	tree := os.DirFS(dir)
	s, err := loadSizeSnapshot(tree, baseline, result, true)
	if err != nil {
		return s, err
	}
	s.graph, err = loadGraphCensus(tree, result.reached)
	if err != nil {
		return s, err
	}
	s.tests, err = testInventory(tree)
	return s, err
}

func testInventory(tree fs.FS) (map[testName]bool, error) {
	found := map[testName]bool{}
	for _, root := range []string{"internal/provider", "internal/k0rdent"} {
		err := fs.WalkDir(tree, root, func(name string, entry fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case entry.IsDir() && !keepDir(entry.Name()):
				return fs.SkipDir
			case entry.IsDir() || !strings.HasSuffix(name, "_test.go"):
				return nil
			default:
				return readTestNames(tree, name, found)
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

func readTestNames(tree fs.FS, name string, found map[testName]bool) error {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return err
	}
	file, err := parser.ParseFile(token.NewFileSet(), name, raw, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
			found[testName{fn.Name.Name, path.Dir(name)}] = true
		}
	}
	return nil
}

func lifecycleGoldensChanged(ctx context.Context, dir, base string) (bool, error) {
	// #nosec G204 -- comparisonBase checks the full hex base ID. gitBytes pins the selected Git path to an absolute regular file and the diff uses fixed flags and the constant golden directory after --.
	diff, err := gitBytes(dir, exec.CommandContext(ctx, "git", "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", base, "--", goldenDir))
	if err != nil || len(diff) > 0 {
		return len(diff) > 0, err
	}
	untracked, err := gitBytes(dir, exec.CommandContext(ctx, "git", "ls-files", "--others", "--exclude-standard", "-z", "--", goldenDir))
	return len(untracked) > 0, err
}

func gitBytes(dir string, cmd *exec.Cmd) ([]byte, error) {
	if err := execpath.CheckGitOperation(cmd.Args[1:]); err != nil {
		return nil, err
	}
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", cmd.Args[1], err, strings.TrimSpace(stderr.String()))
	}
	return raw, nil
}

func writeCodeSize(dir, name string, result report) error {
	if result.Managed == 0 {
		return errors.New("code-size writer requires managed-resource documentation")
	}
	if result.ScopeWarning != "" {
		return fmt.Errorf("cannot write an incomplete census: %s", result.ScopeWarning)
	}
	target := filepath.Join(dir, name)
	file, err := os.CreateTemp(filepath.Dir(target), ".code-size-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	err = errors.Join(writeSizeRows(file, productSizes(result)), file.Chmod(0o644), file.Close())
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), target)
}

func writeSizeRows(out io.Writer, values sizes) error {
	var text strings.Builder
	text.WriteString("# product\tmeasure\tvalue\n")
	for i, metric := range sizeMetrics {
		fmt.Fprintf(&text, "%s\t%s\t%s\n", metric.product, metric.name, formatSize(i, values[i]))
	}
	_, err := io.WriteString(out, text.String())
	return err
}
