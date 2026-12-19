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

func TestCommentMergeBaseRejectsNonHexOutput(t *testing.T) {
	dir := t.TempDir()
	bad := strings.Repeat("g", 40)
	script := "#!/bin/sh\n[ \"$1\" = merge-base ] || exit 1\nprintf '%s\\n' " + bad + "\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	got, err := commentMergeBase(dir, "main")
	if got != "" || err == nil || !strings.Contains(err.Error(), "invalid Git object ID") {
		t.Fatalf("commentMergeBase returned %q, %v for non-hex Git output", got, err)
	}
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
	put(t, dir, "ci/comment-density.tsv", "provider\t3\t2\nsdk\t0\n")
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
		{"a comment line added in a body warns and leaves the reference", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("// One.", "// Two.", "// Three."))
		}, 0, "a.go\t2\n", "warning: a.go: measured 3 comment lines, recorded 2 (info only)"},
		{"a lower count leaves the reference", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("// One."))
		}, 0, "a.go\t2\n", ""},
		{"the SDK fake stays outside provider ceilings", func(t *testing.T, dir string) {
			const dest = "internal/k0rdent/fake/a.go"
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(dest)), 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, dir, "mv", "a.go", dest)
			put(t, dir, dest, aGo("// One.", "// Two.", "// Three."))
		}, 0, "a.go\t2\n", ""},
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
		{"a trailing comment past the reference warns", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// B is documented.\nfunc B() {} // Trailing.\n", "// One.", "// Two."))
		}, 0, "a.go\t2\n", "warning: a.go: measured 3 comment lines, recorded 2 (info only)"},
		{"a trailing field comment past the reference warns", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// T is documented.\ntype T struct {\n\tN int // Trailing.\n}\n", "// One.", "// Two."))
		}, 0, "a.go\t2\n", "warning: a.go: measured 3 comment lines, recorded 2 (info only)"},
		{"a loose comment between declarations past the reference warns", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGoThen("\n// Loose.\n\n// B is documented.\nfunc B() {}\n", "// One.", "// Two."))
		}, 0, "a.go\t2\n", "warning: a.go: measured 3 comment lines, recorded 2 (info only)"},
		{"a comment above a declaration in a body counts", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("// One.", "// Two.", "// Three.", "var x = 1", "_ = x"))
		}, 0, "a.go\t2\n", "warning: a.go: measured 3 comment lines, recorded 2 (info only)"},
		{"a new file with comments passes and stays unlisted", func(t *testing.T, dir string) {
			put(t, dir, "b.go", "package a\n\n// New.\n// Also new.\n")
		}, 0, "a.go\t2\n", ""},
		{"a Git-quoted path warns against its reference", func(t *testing.T, dir string) {
			put(t, dir, "ci/comment-lines.tsv", "a.go\t2\ndémo.go\t0\n")
			put(t, dir, "démo.go", aGo("// One."))
			git(t, dir, "add", "démo.go")
		}, 0, "a.go\t2\ndémo.go\t0\n", "warning: démo.go: measured 1 comment lines, recorded 0 (info only)"},
		{"an unlisted malformed fixture doesn't block the check", func(t *testing.T, dir string) {
			put(t, dir, "testdata/invalid.go", "package invalid\n\nfunc Broken(")
		}, 0, "a.go\t2\n", ""},
		{"a committed rename above the reference warns", func(t *testing.T, dir string) {
			rename(t, dir)
			put(t, dir, "b/b.go", aGo("// One.", "// Two.", "// Three."))
			git(t, dir, "add", ".")
			commit(t, dir, "move")
		}, 0, "a.go\t2\n", "warning: b/b.go: measured 3 comment lines, recorded 2 (renamed from a.go) (info only)"},
		{"an uncommitted rename above the reference warns", func(t *testing.T, dir string) {
			rename(t, dir)
			put(t, dir, "b/b.go", aGo("// One.", "// Two.", "// Three."))
		}, 0, "a.go\t2\n", "warning: b/b.go: measured 3 comment lines, recorded 2 (renamed from a.go) (info only)"},
		{"a committed rename leaves the reference", func(t *testing.T, dir string) {
			rename(t, dir)
			commit(t, dir, "move")
		}, 0, "a.go\t2\n", ""},
		{"a plain move leaves the reference", func(t *testing.T, dir string) {
			if err := os.Rename(filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")); err != nil {
				t.Fatal(err)
			}
		}, 0, "a.go\t2\n", ""},
		{"a rename onto a listed file preserves both rows", func(t *testing.T, dir string) {
			put(t, dir, "ci/comment-lines.tsv", "a.go\t2\nb/b.go\t5\n")
			rename(t, dir)
			put(t, dir, "d.go", "package a\n")
		}, 0, "a.go\t2\nb/b.go\t5\n", ""},
		{"a raised reference after a rename warns", func(t *testing.T, dir string) {
			rename(t, dir)
			put(t, dir, "ci/comment-lines.tsv", "b/b.go\t5\n")
			git(t, dir, "add", ".")
			commit(t, dir, "raise the renamed ceiling")
		}, 0, "b/b.go\t5\n", "b/b.go ceiling rose from 2 to 5 (renamed from a.go)"},
		{"a directive doesn't count", func(t *testing.T, dir string) {
			put(t, dir, "a.go", "//go:build linux\n\n"+aGoThen("\nvar _ = 1 //nolint:unused\n\nvar _ = 2 //nolint:unused // a reason\n", "// One.", "// Two.", "//line a.go:1"))
		}, 0, "a.go\t2\n", ""},
		{"a block comment counts each line", func(t *testing.T, dir string) {
			put(t, dir, "a.go", aGo("/* One.", "Two.", "Three. */"))
		}, 0, "a.go\t2\n", "warning: a.go: measured 3 comment lines, recorded 2 (info only)"},
		{"a deleted file drops out", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "a.go")); err != nil {
				t.Fatal(err)
			}
		}, 0, "a.go\t2\n", ""},
		{"a deleted file beside a new one drops out", func(t *testing.T, dir string) {
			git(t, dir, "rm", "-q", "a.go")
			put(t, dir, "e.go", "package e\n\n// Unrelated.\nvar E = 1\n")
		}, 0, "a.go\t2\n", ""},
		{"a malformed baseline can't run", func(t *testing.T, dir string) {
			put(t, dir, "ci/comment-lines.tsv", "a.go 2\n")
		}, 2, "a.go 2\n", "want a file, a tab and a count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := scratchRepo(t)
			tc.change(t, dir)
			var stdout, stderr bytes.Buffer
			if got := run([]string{"-baseline", "ci/comment-lines.tsv", "-base", "main"}, dir, &stdout, &stderr); got != tc.want {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", got, tc.want, stdout.String(), stderr.String())
			}
			if got := baseline(t, dir); got != tc.wantBaseline {
				t.Errorf("baseline %q, want %q", got, tc.wantBaseline)
			}
			if got := stderr.String(); !strings.Contains(got, tc.wantStderr) || (tc.wantStderr == "" && got != "") {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}

func TestDefaultBaseUnavailableSkipsComparison(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{name: "default per-file base", args: []string{"-baseline", "ci/comment-lines.tsv"}, want: 0},
		{name: "default density", args: []string{"-density-baseline", "ci/comment-density.tsv"}, want: 0},
		{name: "explicit default per-file", args: []string{"-baseline", "ci/comment-lines.tsv", "-base", "refs/remotes/origin/main"}, want: 2},
		{name: "explicit default density", args: []string{"-base", "refs/remotes/origin/main", "-density-baseline", "ci/comment-density.tsv"}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := scratchRepo(t)
			if tc.name == "default density" {
				put(t, dir, "ci/comment-density.tsv", "provider\t6\t4\nsdk\t0\n")
			}
			var stdout, stderr bytes.Buffer
			if got := run(tc.args, dir, &stdout, &stderr); got != tc.want {
				t.Fatalf("run(%v) = %d, want %d\nstdout: %s\nstderr: %s", tc.args, got, tc.want, stdout.String(), stderr.String())
			}
			if tc.want == 2 && !strings.Contains(stderr.String(), "origin/main") {
				t.Fatalf("explicit base error did not name origin/main: %s", stderr.String())
			}
		})
	}
}

func TestDefaultBaseUsesRemoteMainWithSameNameTag(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	git(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	put(t, dir, "ci/comment-lines.tsv", "a.go\t5\n")
	put(t, dir, "ci/comment-density.tsv", "provider\t3\t5\nsdk\t0\n")
	git(t, dir, "add", "ci")
	commit(t, dir, "raise tracked ceilings")
	git(t, dir, "tag", "origin/main")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"per-file", []string{"-baseline", "ci/comment-lines.tsv"}, "a.go ceiling rose from 2 to 5"},
		{"density", []string{"-density-baseline", "ci/comment-density.tsv"}, "density ceiling rose from 2 over 3 code lines to 5 over 3 code lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(tc.args, dir, &stdout, &stderr); got != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("exit %d, want 0 with %q\nstdout: %s\nstderr: %s", got, tc.want, &stdout, &stderr)
			}
		})
	}
}

func TestRunReportsUnavailableExplicitBase(t *testing.T) {
	for _, args := range [][]string{{"-baseline", "ci/comment-lines.tsv", "-base", "no-such-branch"}, {"-base", "no-such-branch", "-density-baseline", "ci/comment-density.tsv"}} {
		dir := scratchRepo(t)
		var stdout, stderr bytes.Buffer
		if got := run(args, dir, &stdout, &stderr); got != 2 || !strings.Contains(stderr.String(), "no-such-branch") {
			t.Fatalf("run(%v) = %d, want 2 naming the missing base\nstdout: %s\nstderr: %s", args, got, stdout.String(), stderr.String())
		}
	}
}

func TestExplicitCommentBaseIsRequiredBeforeFirstCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"per-file", []string{"-baseline", "ci/comment-lines.tsv", "-base", "no-such-branch"}},
		{"density", []string{"-base", "no-such-branch", "-density-baseline", "ci/comment-density.tsv"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git(t, dir, "init", "-q")
			put(t, dir, "a.go", aGo("// One."))
			put(t, dir, "ci/comment-lines.tsv", "a.go\t0\n")
			put(t, dir, "ci/comment-density.tsv", "provider\t1\t0\nsdk\t0\n")
			var stdout, stderr bytes.Buffer
			if got := run(tc.args, dir, &stdout, &stderr); got != 2 || !strings.Contains(stderr.String(), "no-such-branch") {
				t.Fatalf("run(%v) = %d, want an error naming the missing base\n%s%s", tc.args, got, &stdout, &stderr)
			}
		})
	}
}

func TestExplicitCommentBaseMustContainItsBaseline(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	git(t, dir, "rm", "-q", "ci/comment-lines.tsv")
	commit(t, dir, "remove the reference")
	put(t, dir, "ci/comment-lines.tsv", "a.go\t0\n")

	var stdout, stderr bytes.Buffer
	if got := run([]string{"-baseline", "ci/comment-lines.tsv", "-base", "HEAD"}, dir, &stdout, &stderr); got != 2 || !strings.Contains(stderr.String(), "ci/comment-lines.tsv") {
		t.Fatalf("exit %d, want a read error naming the base reference file\n%s%s", got, &stdout, &stderr)
	}
}

func TestMissingCommentRowWarns(t *testing.T) {
	dir := scratchRepo(t)
	put(t, dir, "ci/comment-lines.tsv", "")
	var stdout, stderr bytes.Buffer
	if got := run([]string{"-baseline", "ci/comment-lines.tsv", "-base", "main"}, dir, &stdout, &stderr); got != 0 || !strings.Contains(stderr.String(), "a.go has no ceiling") {
		t.Fatalf("missing row exit = %d, want 0 naming a.go\nstdout: %s\nstderr: %s", got, stdout.String(), stderr.String())
	}
}

func TestTheRatchetAcceptsAnAbsoluteBaseline(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	var stdout, stderr bytes.Buffer
	args := []string{"-base", "main", "-baseline", filepath.Join(dir, "ci", "comment-lines.tsv")}
	if got := run(args, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("absolute baseline exit = %d, want 0\nstdout: %s\nstderr: %s", got, stdout.String(), stderr.String())
	}
}

func TestWriteRecordsTheCurrentCounts(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	put(t, dir, "b.go", "package a\n\n// New.\n")
	var stdout, stderr bytes.Buffer
	if got := run([]string{"-baseline", "ci/comment-lines.tsv", "-write"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("exit %d: %s", got, stderr.String())
	}
	if got, want := baseline(t, dir), "a.go\t2\nb.go\t1\n"; got != want {
		t.Errorf("baseline %q, want %q", got, want)
	}
}

func TestWriteRejectsPathsThatBreakTheBaseline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, path string }{
		{"tab", "with\ttab.go"},
		{"newline", "with\nnewline.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := scratchRepo(t)
			put(t, dir, tc.path, aGo("// One."))
			git(t, dir, "add", "--", tc.path)
			var stdout, stderr bytes.Buffer
			status := run([]string{"-baseline", "ci/comment-lines.tsv", "-write"}, dir, &stdout, &stderr)
			if status != 2 || !strings.Contains(stderr.String(), "cannot represent") {
				t.Errorf("write exit = %d, want 2 with a path representation error\nstdout: %sstderr: %s", status, &stdout, &stderr)
			}
			if got := baseline(t, dir); got != "a.go\t2\n" {
				t.Errorf("write changed the baseline to %q", got)
			}
			stdout.Reset()
			stderr.Reset()
			if status := run([]string{"-baseline", "ci/comment-lines.tsv", "-base", "main"}, dir, &stdout, &stderr); status != 0 {
				t.Errorf("check after write exited %d, want 0: %s", status, &stderr)
			}
		})
	}
}

func TestChangedCommentReferences(t *testing.T) {
	for _, tc := range []struct {
		name, flag, path, want string
	}{
		{"per-file", "-baseline", "ci/comment-lines.tsv", "a.go ceiling rose from 2 to 5"},
		{"density", "-density-baseline", "ci/comment-density.tsv", "density ceiling rose from 2 over 3 code lines to 5 over 3 code lines"},
		{"per-file-default", "", "", "a.go ceiling rose from 2 to 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := scratchRepo(t)
			put(t, dir, "ci/comment-lines.tsv", "a.go\t5\n")
			put(t, dir, "ci/comment-density.tsv", "provider\t3\t5\nsdk\t0\n")
			git(t, dir, "add", ".")
			commit(t, dir, "raise tracked ceilings")
			check := func(args []string, runDir string) {
				t.Helper()
				var stdout, stderr bytes.Buffer
				if got := run(args, runDir, &stdout, &stderr); got != 0 || !strings.Contains(stderr.String(), tc.want) {
					t.Errorf("run(%v, %q): exit %d, want 0 with %q\nstdout: %s\nstderr: %s", args, runDir, got, tc.want, stdout.String(), stderr.String())
				}
			}
			if tc.flag == "" {
				check([]string{"-baseline", "ci/comment-lines.tsv", "-base", "main"}, dir)
			} else {
				t.Chdir(dir)
				for _, path := range []string{tc.path, filepath.Join(dir, tc.path)} {
					check([]string{"-base", "main", tc.flag, path}, ".")
				}
			}
			git(t, dir, "diff", "--exit-code")
		})
	}
}

func TestLowerFileCountLeavesReferenceClean(t *testing.T) {
	t.Parallel()
	dir := scratchRepo(t)
	put(t, dir, "a.go", aGo("// One."))
	git(t, dir, "add", "a.go")
	commit(t, dir, "drop a comment")

	var stdout, stderr bytes.Buffer
	if got := run([]string{"-baseline", "ci/comment-lines.tsv", "-base", "main"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}
	if want := "Provider per-file comments: 1 lines, recorded 2 across 1 files\n"; stdout.String() != want {
		t.Errorf("stdout %q, want %q", &stdout, want)
	}
	git(t, dir, "diff", "--exit-code", "--", "ci/comment-lines.tsv")
}

func TestInvalidReportInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file, body, diagnostic string
		args                         []string
	}{
		{"malformed density reference", "ci/comment-density.tsv", "provider\t1\t0\nsdk\tbad\n",
			"sdk must list one nonnegative comment-line count", []string{"-density-baseline", "ci/comment-density.tsv"}},
		{"malformed SDK reference", "ci/comment-density.tsv", "provider\tbad\t0\nsdk\t1\n",
			"provider must list positive code lines and nonnegative comment lines", []string{"-sdk-baseline", "ci/comment-density.tsv"}},
		{"missing file reference", "", "", "read the baseline", []string{"-base", "main", "-baseline", "ci/missing.tsv"}},
		{"unknown flag", "", "", "flag provided but not defined", []string{"-unknown"}},
		{"provider Go parse error", "a.go", "package", "parse", []string{"-baseline", "ci/comment-lines.tsv", "-base", "main"}},
		{"density Go parse error", "a.go", "package", "expected", []string{"-density-baseline", "ci/comment-density.tsv"}},
		{"SDK Go parse error", "internal/k0rdent/invalid.go", "package", "parse", []string{"-sdk-baseline", "ci/comment-density.tsv"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := scratchRepo(t)
			put(t, dir, "ci/comment-density.tsv", "provider\t1\t0\nsdk\t0\n")
			if tc.file != "" {
				put(t, dir, tc.file, tc.body)
			}
			var stdout, stderr bytes.Buffer
			if code := run(tc.args, dir, &stdout, &stderr); code != 2 {
				t.Errorf("exit %d, want 2\nstdout: %s\nstderr: %s", code, &stdout, &stderr)
			}
			if !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Errorf("stderr %q does not contain %q", &stderr, tc.diagnostic)
			}
		})
	}
}

func TestSDKGodocRequiresEveryExportedHandwrittenDeclaration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, "provider.go", "package provider\n\nfunc UndocumentedProviderFunc() {}\n")
	put(t, dir, "internal/k0rdent/api.go", `package k0rdent

// API is documented.
func API() {}

func hidden() {}

// Thing is documented.
type Thing struct {
	Field int
}

// Method is documented.
func (Thing) Method() {}

const (
	// Answer is documented.
	Answer = 42
	hiddenAnswer = 0
)

// The grouped variables share a declaration doc.
var (
	First, second int
)
`)
	put(t, dir, "internal/k0rdent/api_test.go", "package k0rdent\n\nfunc ExportedTestHelper() {}\n")
	put(t, dir, "internal/k0rdent/generated.go", "// Code generated by a test. DO NOT EDIT.\npackage k0rdent\n\nfunc GeneratedWithoutDoc() {}\n")
	git(t, dir, "add", ".")

	var stdout, stderr bytes.Buffer
	if got := run([]string{"-sdk-godoc"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("documented SDK exit %d\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}
	if got, want := stdout.String(), "SDK Godoc coverage: 5 of 5 exported symbols documented, 100.00%\n"; got != want {
		t.Fatalf("Godoc output %q, want %q", got, want)
	}

	put(t, dir, "internal/k0rdent/missing.go", "package k0rdent\n\nfunc Missing() {}\n")
	stdout.Reset()
	stderr.Reset()
	if got := run([]string{"-sdk-godoc"}, dir, &stdout, &stderr); got != 1 {
		t.Fatalf("undocumented SDK exit %d, want 1\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}
	want := "internal/k0rdent/missing.go:3: exported func Missing has no doc comment"
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr %q, want it to hold %q", &stderr, want)
	}
}

func TestSDKCommentReferenceWarnsOnAnInlineComment(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, "provider.go", "package provider\n\nfunc F() {\n// Provider comments do not count.\n}\n")
	put(t, dir, "internal/k0rdent/api.go", `package k0rdent

// Import docs count as non-doc comments.
import "fmt"

var _ = fmt.Sprint

// API is a top-level doc.
func API() {
	// First inline comment.
}

func hidden() {}

// Thing is a top-level doc.
type Thing struct {
	// Field docs are not top-level docs.
	Field int
}

const (
	// Answer is a top-level spec doc.
	Answer = 42
)
`)
	put(t, dir, "ci/comment-density.tsv", "provider\t1\t0\nsdk\t3\n")
	git(t, dir, "add", ".")

	var stdout, stderr bytes.Buffer
	if got := run([]string{"-sdk-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("current SDK comments exit %d\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}

	put(t, dir, "internal/k0rdent/extra.go", "package k0rdent\n\n// hiddenExtra is a top-level doc.\nfunc hiddenExtra() {}\n")
	stdout.Reset()
	stderr.Reset()
	if got := run([]string{"-sdk-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("added top-level doc exit %d\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}

	put(t, dir, "internal/k0rdent/extra.go", "package k0rdent\n\n// hiddenExtra is a top-level doc.\nfunc hiddenExtra() {\n\t// Planted inline regression.\n}\n")
	stdout.Reset()
	stderr.Reset()
	if got := run([]string{"-sdk-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("added inline comment exit %d, want 0\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}
	if !strings.Contains(stderr.String(), "warning: SDK non-doc comments: measured 4 lines, recorded 3 (info only)") {
		t.Fatalf("missing warning: %s", &stderr)
	}
	if got := readSDKBaselineForTest(t, dir); got != "provider\t1\t0\nsdk\t3\n" {
		t.Fatalf("report changed the reference to %q", got)
	}
}

func TestLowerSDKCountLeavesReferenceClean(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, "internal/k0rdent/api.go", "package k0rdent\n\n// API is documented.\nfunc API() {}\n")
	put(t, dir, "ci/comment-density.tsv", "provider\t1\t0\nsdk\t2\n")
	git(t, dir, "add", ".")

	var stdout, stderr bytes.Buffer
	if got := run([]string{"-sdk-baseline", "ci/comment-density.tsv"}, dir, &stdout, &stderr); got != 0 {
		t.Fatalf("lower SDK comments exit %d\nstdout: %s\nstderr: %s", got, &stdout, &stderr)
	}
	if got := readSDKBaselineForTest(t, dir); got != "provider\t1\t0\nsdk\t2\n" {
		t.Fatalf("baseline %q, want both rows preserved", got)
	}
	if want := "SDK non-doc comments: 0 lines, recorded 2\n"; stdout.String() != want {
		t.Errorf("stdout %q, want %q", &stdout, want)
	}
}

func readSDKBaselineForTest(t *testing.T, dir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, "ci", "comment-density.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
