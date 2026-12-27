package repocheck

import (
	"bufio"
	"cmp"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// What the tree may hold, as make hygiene, make tracked-ignored and make
// doc-commands check it.

var docFiles = flag.String("doc-files", "", "make doc-commands checks these space-separated .md files instead of every tracked one")

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

// Raise these in a commit that says what earned the files, never to make a
// red run green. MAX_FILES and MAX_TOTAL_BYTES override them for one run.
const (
	maxTrackedFiles = 1000
	maxTrackedBytes = 25 << 20
)

// hygieneProblems fails a committed tree that has grown far past what this
// repository holds. A build cache added by mistake is tens of thousands of
// small files, which no per-file size cap catches, so this counts files and
// total bytes. Sizes come from the object store rather than from disk, so it
// measures what is committed and not what's lying in the working tree.
// trackedIgnored refuses the build output and caches .gitignore names. Nothing
// here refuses a single large file or an archive under the total-bytes limit.
// The repository's push ruleset for them is disabled, so only GitHub's own
// 100 MB file limit applies at push.
func hygieneProblems(t *testing.T, dir string, maxFiles, maxBytes int64) []string {
	t.Helper()
	var files, total int64
	for _, line := range strings.Split(strings.TrimSpace(gitIn(t, dir, "ls-tree", "-r", "-l", "--full-tree", "HEAD")), "\n") {
		if line == "" {
			continue
		}
		files++
		if fields := strings.Fields(line); len(fields) > 3 {
			// A submodule's size is "-".
			if size, err := strconv.ParseInt(fields[3], 10, 64); err == nil {
				total += size
			}
		}
	}
	t.Logf("tracked files %8d  (limit %d)", files, maxFiles)
	t.Logf("tracked bytes %8d  (limit %d)", total, maxBytes)
	var problems []string
	if files > maxFiles {
		problems = append(problems, fmt.Sprintf("%d tracked files exceeds %d. A jump of this size is a directory nobody meant to add, not a feature", files, maxFiles))
	}
	if total > maxBytes {
		problems = append(problems, fmt.Sprintf("tracked content is %d bytes, over %d. Check what was added before raising the limit", total, maxBytes))
	}
	return problems
}

func limitFromEnv(t *testing.T, name string, def int64) int64 {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		t.Fatalf("%s=%q is not a number", name, v)
	}
	return n
}

func TestTheTreeHasNotGrown(t *testing.T) {
	for _, p := range hygieneProblems(t, repoRoot(t), limitFromEnv(t, "MAX_FILES", maxTrackedFiles), limitFromEnv(t, "MAX_TOTAL_BYTES", maxTrackedBytes)) {
		t.Errorf("::error title=Repository hygiene::%s", p)
	}
}

// trackedIgnored is every tracked file a .gitignore rule matches. Such a file
// is almost always a cache added with `git add -f` or before the rule
// existed. Go caches got into history this way once, at ~48k files and
// >1.5 GB, and had to be rewritten out.
func trackedIgnored(t *testing.T, dir string) []string {
	t.Helper()
	return slices.DeleteFunc(strings.Split(gitIn(t, dir, "ls-files", "--cached", "--ignored", "--exclude-standard"), "\n"),
		func(s string) bool { return s == "" })
}

// Fix: `git rm -r --cached <path>` and commit, or remove the ignore rule if
// the file really belongs in the repository.
func TestNoTrackedFileIsIgnored(t *testing.T) {
	files := trackedIgnored(t, repoRoot(t))
	if len(files) == 0 {
		return
	}
	byDir := map[string]int{}
	for _, f := range files {
		parts := strings.SplitN(f, "/", 3)
		byDir[strings.Join(parts[:min(2, len(parts))], "/")]++
	}
	dirs := slices.SortedFunc(maps.Keys(byDir), func(a, b string) int { return cmp.Or(cmp.Compare(byDir[b], byDir[a]), cmp.Compare(a, b)) })
	var b strings.Builder
	fmt.Fprintf(&b, "::error title=tracked files match .gitignore::%d tracked file(s) match an ignore rule. Remove them with 'git rm -r --cached <path>' or drop the rule.\n\nBy directory (top two path components):\n", len(files))
	for _, d := range dirs[:min(20, len(dirs))] {
		fmt.Fprintf(&b, "%7d %s\n", byDir[d], d)
	}
	fmt.Fprintf(&b, "\nFirst files:\n%s", strings.Join(files[:min(20, len(files))], "\n"))
	t.Error(b.String())
}

// Each hygiene gate fires on a repository built to trip it, and passes a
// clean one, so neither is simply always red or always green.
func TestHygieneGatesFire(t *testing.T) {
	t.Parallel()
	repo := func(t *testing.T, files map[string]string, force ...string) string {
		t.Helper()
		files["kept.txt"] = "ok\n"
		dir := writeTree(t, files)
		gitIn(t, dir, "init", "-q")
		gitIn(t, dir, "add", "-A")
		if len(force) > 0 {
			gitIn(t, dir, append([]string{"add", "-f"}, force...)...)
		}
		gitIn(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "t")
		return dir
	}
	many := func(n, size int) map[string]string {
		files := map[string]string{}
		for i := range n {
			files[fmt.Sprintf("cache/f%d", i)] = strings.Repeat("x", size)
		}
		return files
	}
	contains := func(problems []string, want string) bool {
		return slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) })
	}

	t.Run("a tracked file an ignore rule covers", func(t *testing.T) {
		t.Parallel()
		dir := repo(t, map[string]string{".gitignore": "*.log\n", "thing.log": "cached\n"}, "thing.log")
		if got := trackedIgnored(t, dir); !slices.Equal(got, []string{"thing.log"}) {
			t.Fatalf("an ignored-but-tracked file was accepted: %v", got)
		}
	})
	t.Run("a tree with nothing forced past a rule", func(t *testing.T) {
		t.Parallel()
		if got := trackedIgnored(t, repo(t, map[string]string{".gitignore": "*.log\n"})); len(got) > 0 {
			t.Fatalf("a tree with no tracked ignored file was rejected: %v", got)
		}
	})
	// Many small files rather than one big one, which a size cap alone would
	// not catch.
	t.Run("a file-count explosion", func(t *testing.T) {
		t.Parallel()
		if p := hygieneProblems(t, repo(t, many(60, 2)), 20, maxTrackedBytes); !contains(p, "tracked files exceeds") {
			t.Fatalf("a file-count explosion was accepted: %v", p)
		}
	})
	t.Run("total size, with every file small", func(t *testing.T) {
		t.Parallel()
		if p := hygieneProblems(t, repo(t, many(10, 20000)), maxTrackedFiles, 50000); !contains(p, "tracked content is") {
			t.Fatalf("an oversized tree was accepted: %v", p)
		}
	})
	t.Run("a clean tree", func(t *testing.T) {
		t.Parallel()
		if p := hygieneProblems(t, repo(t, map[string]string{}), maxTrackedFiles, maxTrackedBytes); len(p) > 0 {
			t.Fatalf("a clean tree was rejected: %v", p)
		}
	})
}

var (
	fenceLine  = regexp.MustCompile(`^\s*(` + "```+|~~~+" + `)\s*([\w-]*)`)
	shellHashe = regexp.MustCompile(`^\s*#|\S\s+#(\s|$)`)
)

// docCommentProblems is each # comment in a shell block of the Markdown at
// paths. Interactive zsh, the macOS default, doesn't treat # as a comment,
// so a pasted `cd ../cluster   # or ../cluster-own-project` fails with "cd:
// too many arguments". docs/resources/ counts too: tfplugindocs writes it
// from each resource's import.sh, so import.sh holds commands only.
func docCommentProblems(t *testing.T, root string, paths []string) []string {
	t.Helper()
	var problems []string
	for _, path := range paths {
		file := path
		if !filepath.IsAbs(file) {
			file = filepath.Join(root, path)
		}
		f, err := os.Open(file) //nolint:gosec // a tracked page, or one make doc-commands FILES= names
		if err != nil {
			t.Fatal(err)
		}
		fence, shell := "", false
		scanner := bufio.NewScanner(f)
		scanner.Buffer(nil, 1<<20)
		for n := 1; scanner.Scan(); n++ {
			line := strings.TrimSuffix(scanner.Text(), "\r")
			if m := fenceLine.FindStringSubmatch(line); m != nil {
				switch {
				case fence == "":
					fence, shell = m[1], slices.Contains([]string{"sh", "bash", "shell", "zsh"}, m[2])
				case m[1][0] == fence[0] && len(m[1]) >= len(fence):
					fence, shell = "", false
				}
				continue
			}
			if shell && shellHashe.MatchString(line) {
				problems = append(problems, fmt.Sprintf("::error file=%s,line=%d::a # comment in a shell block breaks when pasted into zsh. Move it into the prose\n%s:%d: %s", path, n, path, n, line))
			}
		}
		_ = f.Close()
		if err := scanner.Err(); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	return problems
}

func TestDocShellBlocksPasteIntoZsh(t *testing.T) {
	root := repoRoot(t)
	paths := strings.Fields(*docFiles)
	if len(paths) == 0 {
		paths = slices.DeleteFunc(strings.Split(gitIn(t, root, "ls-files", "*.md"), "\n"), func(s string) bool { return s == "" })
	}
	for _, p := range docCommentProblems(t, root, paths) {
		t.Error(p)
	}
}

// The gate fails on each kind of comment it exists to catch, and passes what
// a shell block may hold.
func TestDocShellBlockCommentsAreRefused(t *testing.T) {
	t.Parallel()
	page := func(tag, line string) string { return fmt.Sprintf("Text.\n\n```%s\n%s\n```\n", tag, line) }
	for _, c := range []struct {
		name, page string
		refused    bool
	}{
		{"a trailing comment", page("sh", "cd ../cluster          # or ../cluster-own-project"), true},
		{"a comment on its own line", page("bash", "# Get a token"), true},
		{"an indented comment", page("shell", "    # indented"), true},
		{"a plain command", page("sh", "cd ../cluster"), false},
		{"a # that isn't a comment", page("sh", `echo "${#list[@]}" https://example.com/#anchor`), false},
		{"a comment in a block that isn't shell", page("hcl", `prefix = "jdoe" # yours`), false},
		{"a shell block shown inside another block", "Text.\n\n````md\n```sh\nls  # nested\n```\n````\n", false},
	} {
		root := writeTree(t, map[string]string{"page.md": c.page})
		if got := len(docCommentProblems(t, root, []string{"page.md"})) > 0; got != c.refused {
			t.Errorf("%s: refused %v, want %v", c.name, got, c.refused)
		}
	}
}
