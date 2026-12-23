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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestRemovedNameAuditHasNoTroubleshootingReferences(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"TESTING.md", "docs/design/real-api-runners.md"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), name))
		if err != nil {
			t.Fatal(err)
		}
		for _, stale := range []string{"nameaudit", "name-audit", "name audit", "Places a rename must edit"} {
			if strings.Contains(string(raw), stale) {
				t.Errorf("%s still refers to the removed name audit through %q", name, stale)
			}
		}
	}
}

// What the tree may hold, as make hygiene, make tracked-ignored and make
// doc-commands check it.

var docFiles = flag.String("doc-files", "", "make doc-commands checks these space-separated .md files instead of every tracked one")

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var extra []string
	if index, ok := os.LookupEnv("GIT_INDEX_FILE"); ok {
		extra = append(extra, "GIT_INDEX_FILE="+index)
	}
	return gitInEnv(t, dir, testutil.GitEnv(extra...), args...)
}

func gitInScratch(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitInEnv(t, dir, testutil.GitEnv(), args...)
}

func gitInEnv(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

// Raise this in a commit that says what earned the bytes, never to make a
// red run green. MAX_TOTAL_BYTES overrides it for one run. The file count is
// printed for information only.
const maxTrackedBytes = 25 << 20

// The per-file rules GitHub would enforce at push as a ruleset. GitHub
// doesn't offer push rules on public repositories, so hygieneProblems holds
// the same rules on every PR, and secret-scanning push protection is on for
// credentials. .gitignore names most of these paths and extensions too, but
// a PR can drop an ignore rule and add the file in the same change, which
// make tracked-ignored then passes. These hold whatever .gitignore says.
const maxTrackedFileBytes = 2 << 20

var (
	// The generated client is 1.5 MB and grows with the API.
	maxFileSizeExempt = []string{"internal/k0rdent/client.gen.go"}
	restrictedPaths   = []string{
		"**/go-cache/**",
		"**/build-cache/**",
		"**/lint-cache/**",
		"**/gocache/**",
		"**/gomodcache/**",
		"**/.gocache/**",
		"**/.gomodcache/**",
		"**/.golangci-cache/**",
		"**/.cache/**",
		"dist/**",
		".tools/**",
		"**/.terraform/**",
		".demo/**",
		".conformance/**",
		".live/**",
		"campaign/**/go.mod",
		"campaign/**/go.sum",
		"campaign/**/*.go",
	}
	restrictedExtensions = []string{"zip", "tar", "gz", "tgz", "exe", "dll", "so", "dylib", "test", "tfstate", "tfplan"}
	restrictedPathRes    = globsToRegexps(restrictedPaths)
)

// globsToRegexps compiles push-rule globs. "**/" is zero or more
// directories, "**" is anything, and "*" and "?" stay within one path
// component.
func globsToRegexps(globs []string) []*regexp.Regexp {
	res := make([]*regexp.Regexp, 0, len(globs))
	for _, g := range globs {
		var b strings.Builder
		b.WriteString("^")
		for i := 0; i < len(g); i++ {
			switch {
			case strings.HasPrefix(g[i:], "**/"):
				b.WriteString("(?:.*/)?")
				i += 2
			case strings.HasPrefix(g[i:], "**"):
				b.WriteString(".*")
				i++
			case g[i] == '*':
				b.WriteString("[^/]*")
			case g[i] == '?':
				b.WriteString("[^/]")
			default:
				b.WriteString(regexp.QuoteMeta(g[i : i+1]))
			}
		}
		b.WriteString("$")
		res = append(res, regexp.MustCompile(b.String()))
	}
	return res
}

// fileRuleProblems is each rule one committed file breaks, naming the file
// and the rule.
func fileRuleProblems(path string, size int64) []string {
	var problems []string
	if size > maxTrackedFileBytes && !slices.Contains(maxFileSizeExempt, path) {
		problems = append(problems, fmt.Sprintf("%s is %d bytes, over the %d-byte (2 MB) file size limit", path, size, maxTrackedFileBytes))
	}
	for i, re := range restrictedPathRes {
		if re.MatchString(path) {
			problems = append(problems, fmt.Sprintf("%s is under the restricted path %s", path, restrictedPaths[i]))
			break
		}
	}
	base := strings.ToLower(filepath.Base(path))
	for _, ext := range restrictedExtensions {
		if strings.HasSuffix(base, "."+ext) {
			problems = append(problems, fmt.Sprintf("%s has the restricted extension .%s", path, ext))
			break
		}
	}
	return problems
}

// hygieneProblems fails a committed tree that has grown far past what this
// repository holds, or that holds a file the per-file rules above refuse. A
// build cache added by mistake is tens of thousands of small files, which no
// per-file size cap catches, so this also counts files and total bytes.
// Sizes come from the object store rather than from disk, so it measures
// what's committed and not what's lying in the working tree. It checks the
// tree at HEAD only, not each commit in a range: a PR's tree is what merges.
func hygieneProblems(t *testing.T, dir string, maxBytes int64) []string {
	t.Helper()
	var files, total int64
	var problems []string
	for _, entry := range strings.Split(gitInScratch(t, dir, "ls-tree", "-r", "-l", "-z", "--full-tree", "HEAD"), "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		files++
		// A submodule's size is "-".
		var size int64
		if fields := strings.Fields(meta); len(fields) > 3 {
			if n, err := strconv.ParseInt(fields[3], 10, 64); err == nil {
				size = n
			}
		}
		total += size
		problems = append(problems, fileRuleProblems(path, size)...)
	}
	t.Logf("tracked files %8d  (information only)", files)
	t.Logf("tracked bytes %8d  (limit %d)", total, maxBytes)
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
	for _, p := range hygieneProblems(t, repoRoot(t), limitFromEnv(t, "MAX_TOTAL_BYTES", maxTrackedBytes)) {
		t.Errorf("::error title=Repository hygiene::%s", p)
	}
}

var staged = flag.String("staged", "", "make hygiene-staged checks the files staged for the next commit in this repository")

// TestStagedFilesKeepTheFileRules holds what a commit is about to add to the
// per-file rules, so the opt-in pre-commit hook refuses a state file or an
// archive before it's committed. On a public repository a pushed branch is
// public at once, and CI only keeps it out of main.
func TestStagedFilesKeepTheFileRules(t *testing.T) {
	if *staged == "" {
		t.Skip("make hygiene-staged runs it with -staged")
	}
	dir := *staged
	for _, path := range strings.Split(gitIn(t, dir, "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR"), "\x00") {
		if path == "" {
			continue
		}
		size, err := strconv.ParseInt(strings.TrimSpace(gitIn(t, dir, "cat-file", "-s", ":"+path)), 10, 64)
		if err != nil {
			t.Fatalf("the staged size of %s: %v", path, err)
		}
		for _, p := range fileRuleProblems(path, size) {
			t.Errorf("::error title=Repository hygiene::%s", p)
		}
	}
}

func TestStagedHygieneUsesPendingCommitIndex(t *testing.T) {
	dir := hygieneRepo(t, map[string]string{})
	writeReleaseFixture(t, dir, "unrelated.tfstate", "{}\n", 0o600)
	writeReleaseFixture(t, dir, "pending.txt", "pending\n", 0o600)
	writeReleaseFixture(t, dir, "pending.tfstate", "{}\n", 0o600)
	gitInScratch(t, dir, "add", "--", "unrelated.tfstate")

	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "pending-index"))
	expectReleaseTool(t, []int{0}, dir, "git", "read-tree", "HEAD")
	expectReleaseTool(t, []int{0}, dir, "git", "add", "--", "pending.txt")
	args := []string{"-test.run=^TestStagedFilesKeepTheFileRules$", "-staged=" + dir}
	expectReleaseTool(t, []int{0}, dir, os.Args[0], args...)

	expectReleaseTool(t, []int{0}, dir, "git", "add", "--", "pending.tfstate")
	out := expectReleaseTool(t, []int{1}, dir, os.Args[0], args...)
	if !strings.Contains(out, "pending.tfstate has the restricted extension .tfstate") {
		t.Errorf("staged hygiene did not report the file in the pending index:\n%s", out)
	}
}

// trackedIgnored is every tracked file a .gitignore rule matches. Such a file
// is almost always a cache added with `git add -f` or before the rule
// existed. Go caches got into history this way once, at ~48k files and
// >1.5 GB, and had to be rewritten out.
func trackedIgnored(t *testing.T, dir string) []string {
	t.Helper()
	return slices.DeleteFunc(strings.Split(gitInScratch(t, dir, "ls-files", "--cached", "--ignored", "--exclude-standard"), "\n"),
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

// hygieneRepo is a committed repository of files and kept.txt, with force
// added past the ignore rules.
func hygieneRepo(t *testing.T, files map[string]string, force ...string) string {
	t.Helper()
	files["kept.txt"] = "ok\n"
	dir := writeTree(t, files)
	gitInScratch(t, dir, "init", "-q")
	gitInScratch(t, dir, "add", "-A")
	if len(force) > 0 {
		gitInScratch(t, dir, append([]string{"add", "-f"}, force...)...)
	}
	gitInScratch(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "t")
	return dir
}

// manyFiles is n files under cache/ of size bytes each.
func manyFiles(n, size int) map[string]string {
	files := map[string]string{}
	for i := range n {
		files[fmt.Sprintf("cache/f%d", i)] = strings.Repeat("x", size)
	}
	return files
}

// anyContains says whether any problem holds want.
func anyContains(problems []string, want string) bool {
	return slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) })
}

// Each hygiene gate fires on a repository built to trip it, and passes a
// clean one, so neither is simply always red or always green.
func TestHygieneGatesFire(t *testing.T) {
	t.Parallel()
	checkTrackedIgnoreGate(t)
	checkTreeSizeGates(t)
	// Each per-file rule names the file and the rule. The limits are the
	// real ones, so a tree must break only the rule under test.
	for _, c := range []struct {
		name, path, body, want string
	}{
		{"a file over 2 MB", "big.bin", strings.Repeat("x", 3<<20), "big.bin is 3145728 bytes, over the 2097152-byte (2 MB) file size limit"},
		{"a restricted extension", "x.tfstate", "{}\n", "x.tfstate has the restricted extension .tfstate"},
		{"a restricted extension, upper case", "dl/tool.ZIP", "x", "dl/tool.ZIP has the restricted extension .zip"},
		{"a restricted top-level path", "dist/terraform-provider", "x", "dist/terraform-provider is under the restricted path dist/**"},
		{"a restricted path at any depth", "a/b/.terraform/providers/p", "x", "a/b/.terraform/providers/p is under the restricted path **/.terraform/**"},
		{"a Go module in a campaign checkout", "campaign/run1/scratch-client/go.mod", "x", "is under the restricted path campaign/**/go.mod"},
		{"Go source in a campaign checkout", "campaign/run1/scratch-client/client.go", "x", "is under the restricted path campaign/**/*.go"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if p := hygieneProblems(t, hygieneRepo(t, map[string]string{c.path: c.body}), maxTrackedBytes); !anyContains(p, c.want) {
				t.Fatalf("%s was accepted, want %q in %v", c.path, c.want, p)
			}
		})
	}
	t.Run("the generated client past 2 MB", func(t *testing.T) {
		t.Parallel()
		big := hygieneRepo(t, map[string]string{"internal/k0rdent/client.gen.go": strings.Repeat("x", 3<<20)})
		if p := hygieneProblems(t, big, maxTrackedBytes); len(p) > 0 {
			t.Fatalf("the exempt generated client was rejected: %v", p)
		}
	})
	t.Run("names like the rules that the rules don't cover", func(t *testing.T) {
		t.Parallel()
		near := map[string]string{"docs/dist/page.md": "x", "campaign/scratch-client.md": "x", "tools/zip.go": "x", "x.tfstate.md": "x"}
		if p := hygieneProblems(t, hygieneRepo(t, near), maxTrackedBytes); len(p) > 0 {
			t.Fatalf("a file no rule covers was rejected: %v", p)
		}
	})
	t.Run("a clean tree", func(t *testing.T) {
		t.Parallel()
		if p := hygieneProblems(t, hygieneRepo(t, map[string]string{}), maxTrackedBytes); len(p) > 0 {
			t.Fatalf("a clean tree was rejected: %v", p)
		}
	})
}

func checkTrackedIgnoreGate(t *testing.T) {
	t.Helper()
	t.Run("a tracked file an ignore rule covers", func(t *testing.T) {
		t.Parallel()
		dir := hygieneRepo(t, map[string]string{".gitignore": "*.log\n", "thing.log": "cached\n"}, "thing.log")
		if got := trackedIgnored(t, dir); !slices.Equal(got, []string{"thing.log"}) {
			t.Fatalf("an ignored-but-tracked file was accepted: %v", got)
		}
	})
	t.Run("a tree with nothing forced past a rule", func(t *testing.T) {
		t.Parallel()
		if got := trackedIgnored(t, hygieneRepo(t, map[string]string{".gitignore": "*.log\n"})); len(got) > 0 {
			t.Fatalf("a tree with no tracked ignored file was rejected: %v", got)
		}
	})
}

func checkTreeSizeGates(t *testing.T) {
	t.Helper()
	t.Run("total size, with every file small", func(t *testing.T) {
		t.Parallel()
		if p := hygieneProblems(t, hygieneRepo(t, manyFiles(10, 20000)), 50000); !anyContains(p, "tracked content is") {
			t.Fatalf("an oversized tree was accepted: %v", p)
		}
	})
}

var (
	fenceLine  = regexp.MustCompile(`^\s*(` + "```+|~~~+" + `)\s*([\w-]*)`)
	shellHashe = regexp.MustCompile(`^\s*#|\S\s+#(\s|$)`)
)

// docCommentProblems reports # comments and invalid syntax in shell blocks of
// the Markdown at paths. Interactive zsh, the macOS default, doesn't treat # as a comment,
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
		problems = append(problems, fileCommentProblems(t, file, path)...)
	}
	return problems
}

// fileCommentProblems checks the shell blocks of one Markdown file, named by path.
func fileCommentProblems(t *testing.T, file, path string) []string {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var problems []string
	fence, shell := "", false
	var block strings.Builder
	blockStart := 0
	checkSyntax := func() {
		cmd := exec.Command("zsh", "-n")
		cmd.Stdin = strings.NewReader(block.String())
		out, err := cmd.CombinedOutput()
		if err != nil {
			problems = append(problems, fmt.Sprintf("::error file=%s,line=%d::shell block does not parse in zsh: %v\n%s", path, blockStart, err, out))
		}
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if m := fenceLine.FindStringSubmatch(line); m != nil {
			switch {
			case fence == "":
				fence, shell = m[1], slices.Contains([]string{"sh", "bash", "shell", "zsh"}, m[2])
				blockStart = n + 1
				block.Reset()
				continue
			case m[1][0] == fence[0] && len(m[1]) >= len(fence) && strings.TrimSpace(line) == m[1]:
				if shell {
					checkSyntax()
				}
				fence, shell = "", false
				continue
			}
		}
		if shell {
			block.WriteString(line)
			block.WriteByte('\n')
			if shellHashe.MatchString(line) {
				problems = append(problems, fmt.Sprintf("::error file=%s,line=%d::a # comment in a shell block breaks when pasted into zsh. Move it into the prose\n%s:%d: %s", path, n, path, n, line))
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if shell {
		checkSyntax()
	}
	return problems
}

func trackedDocFiles(t *testing.T, root string) []string {
	t.Helper()
	return slices.DeleteFunc(strings.Split(gitInScratch(t, root, "ls-files", "-z", "--", "*.md"), "\x00"), func(s string) bool { return s == "" })
}

func TestDocShellBlocksPasteIntoZsh(t *testing.T) {
	root := repoRoot(t)
	paths := strings.Fields(*docFiles)
	if len(paths) == 0 {
		paths = trackedDocFiles(t, root)
	}
	for _, p := range docCommentProblems(t, root, paths) {
		t.Error(p)
	}
}

func TestDocShellBlocksAcceptNonASCIITrackedFilename(t *testing.T) {
	root := t.TempDir()
	page := "Text.\n\n```sh\ncd ../cluster\n```\n"
	if err := os.WriteFile(filepath.Join(root, "café.md"), []byte(page), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInScratch(t, root, "init", "-q")
	gitInScratch(t, root, "add", "--", "café.md")
	if problems := docCommentProblems(t, root, trackedDocFiles(t, root)); len(problems) > 0 {
		t.Fatalf("a clean accented filename produced diagnostics: %v", problems)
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
		{"an unmatched quote", page("sh", `echo "unterminated`), true},
		{"a fence-like line inside a quoted string", "Text.\n\n~~~sh\nvalue=\"before\n~~~text\nafter\"\n~~~\n", false},
		{"a # that isn't a comment", page("sh", `echo "${#list[@]}" https://example.com/#anchor`), false},
		{"a comment in a block that isn't shell", page("hcl", `prefix = "jdoe" # yours`), false},
		{"a shell block shown inside another block", "Text.\n\n````md\n```sh\nls  # nested\n```\n````\n", false},
		{"a heading after a shell block ends", page("sh", "ls") + "\n# Next\n", false},
	} {
		root := writeTree(t, map[string]string{"page.md": c.page})
		if got := len(docCommentProblems(t, root, []string{"page.md"})) > 0; got != c.refused {
			t.Errorf("%s: refused %v, want %v", c.name, got, c.refused)
		}
	}
}
