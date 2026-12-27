package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

// A scratch repository with one file of two comment lines in a function body
// and a baseline that records them, committed on main and checked out on a
// branch. Each case changes one thing and checks the exit code and the
// baseline the run leaves.
func scratchRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	put(t, dir, "a.go", aGo("// One.", "// Two."))
	put(t, dir, "internal/k0rdent/c.go", "package k0rdent\n\nfunc C() {\n\t// Not counted.\n}\n")
	put(t, dir, "ci/comment-lines.tsv", "a.go\t2\n")
	git(t, dir, "add", ".")
	commit(t, dir, "base")
	git(t, dir, "checkout", "-q", "-b", "work")
	return dir
}

// aGo is a.go with a documented A whose body holds the given lines, then rest.
func aGo(body ...string) string {
	return aGoThen("", body...)
}

func aGoThen(rest string, body ...string) string {
	var b strings.Builder
	b.WriteString("package a\n\n// A is documented, and its doc comment doesn't count.\nfunc A() {\n")
	for _, line := range body {
		b.WriteString("\t" + line + "\n")
	}
	b.WriteString("}\n" + rest)
	return b.String()
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = testutil.GitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func commit(t *testing.T, dir, message string) {
	t.Helper()
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", message)
}

// The ceiling moves with a.go to b/b.go.
func rename(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "mv", "a.go", "b/b.go")
}

func put(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func baseline(t *testing.T, dir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, "ci", "comment-lines.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestTheRatchet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		change       func(t *testing.T, dir string)
		want         int
		wantBaseline string
		wantStderr   string
	}{
		{"unchanged passes", func(*testing.T, string) {}, 0, "a.go\t2\n", ""},
		{"a comment line added in a body fails and writes nothing", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("// One.", "// Two.", "// Three."))
		}, 1, "a.go\t2\n", "a.go: 3 comment lines, ceiling 2"},
		{"a comment line removed passes and lowers the ceiling", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("// One."))
		}, 0, "a.go\t1\n", ""},
		{"a documented exported function passes", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// B does one thing.\n// It takes nothing\n// and returns nothing.\nfunc B() {}\n", "// One.", "// Two."))
		}, 0, "a.go\t2\n", ""},
		{"documented declarations pass in a file whose ceiling is 0", func(t *testing.T, dir string) {
			put(t, dir, "ci/comment-lines.tsv", "a.go\t2\nz.go\t0\n")
			put(t, dir, "z.go", `// Package z has a package doc.
package z

import (
	// fmt has an import doc.
	"fmt"
)

// Limits has a group doc.
const (
	// Low has a spec doc.
	Low = 1
	// High has a spec doc.
	High = 2
)

// T has a type doc.
type T struct {
	// N has a field doc.
	N int
}

type (
	// U has a type spec doc.
	U int
)

// I has a type doc.
type I interface {
	// M has a method doc.
	M()
}

// F has a function doc
// that runs to
// three lines.
func F() { fmt.Println(Low, High) }

// G has a method doc.
func (T) G() {}
`)
		}, 0, "a.go\t2\nz.go\t0\n", ""},
		{"a trailing comment past the ceiling fails", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// B is documented.\nfunc B() {} // Trailing.\n", "// One.", "// Two."))
		}, 1, "a.go\t2\n", "a.go: 3 comment lines, ceiling 2"},
		{"a trailing field comment past the ceiling fails", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// T is documented.\ntype T struct {\n\tN int // Trailing.\n}\n", "// One.", "// Two."))
		}, 1, "a.go\t2\n", "a.go: 3 comment lines, ceiling 2"},
		{"a loose comment between declarations past the ceiling fails", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// Loose.\n\n// B is documented.\nfunc B() {}\n", "// One.", "// Two."))
		}, 1, "a.go\t2\n", "a.go: 3 comment lines, ceiling 2"},
		{"a comment above a declaration in a body counts", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("// One.", "// Two.", "// Three.", "var x = 1", "_ = x"))
		}, 1, "a.go\t2\n", "a.go: 3 comment lines, ceiling 2"},
		{"a new file with comments passes and stays unlisted", func(t *testing.T, dir string) {
			put(t, dir, "b.go", "package a\n\n// New.\n// Also new.\n")
		}, 0, "a.go\t2\n", ""},
		{"a committed rename that grows past the ceiling fails", func(t *testing.T, dir string) {
			rename(t, dir)
			put(t, dir, "b/b.go", aGo("// One.", "// Two.", "// Three."))
			git(t, dir, "add", ".")
			commit(t, dir, "move")
		}, 1, "a.go\t2\n", "b/b.go: 3 comment lines, ceiling 2 (renamed from a.go)"},
		{"an uncommitted rename that grows past the ceiling fails", func(t *testing.T, dir string) {
			rename(t, dir)
			put(t, dir, "b/b.go", aGo("// One.", "// Two.", "// Three."))
		}, 1, "a.go\t2\n", "b/b.go: 3 comment lines, ceiling 2 (renamed from a.go)"},
		{"a committed rename without growth passes and moves the ceiling", func(t *testing.T, dir string) {
			rename(t, dir)
			commit(t, dir, "move")
		}, 0, "b/b.go\t2\n", ""},
		{"a plain mv without growth passes and moves the ceiling", func(t *testing.T, dir string) {
			if err := os.Rename(filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")); err != nil {
				t.Fatal(err)
			}
		}, 0, "b.go\t2\n", ""},
		{"a rename onto a listed file drops the old row", func(t *testing.T, dir string) {
			put(t, dir, "ci/comment-lines.tsv", "a.go\t2\nb/b.go\t5\n")
			rename(t, dir)
			put(t, dir, "d.go", "package a\n")
		}, 0, "b/b.go\t2\n", ""},
		{"a directive doesn't count", func(t *testing.T, dir string) {
			put(t, dir, "a.go", "//go:build linux\n\n"+aGoThen("\nvar _ = 1 //nolint:unused\n\nvar _ = 2 //nolint:unused // a reason\n", "// One.", "// Two.", "//line a.go:1"))
		}, 0, "a.go\t2\n", ""},
		{"a block comment counts each line", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("/* One.", "Two.", "Three. */"))
		}, 1, "a.go\t2\n", "a.go: 3 comment lines, ceiling 2"},
		{"a deleted file drops out", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "a.go")); err != nil {
				t.Fatal(err)
			}
		}, 0, "", ""},
		{"a deleted file beside a new one drops out", func(t *testing.T, dir string) {
			git(t, dir, "rm", "-q", "a.go")
			put(t, dir, "e.go", "package e\n\n// Unrelated.\nvar E = 1\n")
		}, 0, "", ""},
		{"a malformed baseline can't run", func(t *testing.T, dir string) {
			put(t, dir, "ci/comment-lines.tsv", "a.go 2\n")
		}, 2, "a.go 2\n", "want a file, a tab and a count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := scratchRepo(t)
			tc.change(t, dir)
			var stdout, stderr bytes.Buffer
			if got := run([]string{"-base", "main"}, dir, &stdout, &stderr); got != tc.want {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", got, tc.want, stdout.String(), stderr.String())
			}
			if got := baseline(t, dir); got != tc.wantBaseline {
				t.Errorf("baseline %q, want %q", got, tc.wantBaseline)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}

func TestWriteRecordsTheCurrentCounts(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	put(t, dir, "b.go", "package a\n\n// New.\n")
	var stdout, stderr bytes.Buffer
	if got := run([]string{"-write"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("exit %d: %s", got, stderr.String())
	}
	if got, want := baseline(t, dir), "a.go\t2\nb.go\t1\n"; got != want {
		t.Errorf("baseline %q, want %q", got, want)
	}
}

// CI runs the ratchet, then fails when the baseline it leaves differs from the
// committed one.
func TestCIFailsWhenALowerCeilingIsNotCommitted(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	put(t, dir, "a.go", aGo("// One."))
	git(t, dir, "add", "a.go")
	commit(t, dir, "drop a comment")
	var stdout, stderr bytes.Buffer
	if got := run([]string{"-base", "main"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("exit %d: %s", got, stderr.String())
	}
	diff := exec.Command("git", "diff", "--exit-code", "--", "ci/comment-lines.tsv")
	diff.Dir = dir
	diff.Env = testutil.GitEnv()
	if err := diff.Run(); err == nil {
		t.Fatal("git diff --exit-code passed with the lower ceiling uncommitted")
	}
	git(t, dir, "add", "ci/comment-lines.tsv")
	commit(t, dir, "lower the ceiling")
	if got := run([]string{"-base", "main"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("exit %d: %s", got, stderr.String())
	}
	git(t, dir, "diff", "--exit-code", "--", "ci/comment-lines.tsv")
}
