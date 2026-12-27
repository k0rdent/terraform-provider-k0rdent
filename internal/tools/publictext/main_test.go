package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/publictext"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// The check has to fail on a planted hit, pass an allowlisted one, read the
// index with --staged, exit 2 rather than 0 when it can't run, and the hooks
// and pr-text.yml's step have to pass its exit code on. It runs against a
// scratch repository holding this repository's own deny-list and allowlist,
// and a hashed.txt of made-up names.
//
// Every planted hit is assembled at run time, so this file holds none itself.

// scratch is a repository the check runs in, with the tool built once.
type scratch struct {
	t        *testing.T
	dir, bin string
	repo     string // this repository
	out      string // what the last run printed
}

const hashedRulesFile = ".github/public-text/hashed.txt"

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

func newScratch(t *testing.T) *scratch {
	t.Helper()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	s := &scratch{t: t, dir: t.TempDir(), bin: filepath.Join(t.TempDir(), "publictext"), repo: repo}
	if out, berr := exec.Command("go", "build", "-o", s.bin, ".").CombinedOutput(); berr != nil {
		t.Fatalf("build: %v\n%s", berr, out)
	}
	s.git("init", "-q")
	own := func(f string) string {
		raw, rerr := os.ReadFile(filepath.Join(repo, ".github", "public-text", f))
		if rerr != nil {
			t.Fatal(rerr)
		}
		return string(raw)
	}
	for _, f := range []string{"denylist.txt", "allowlist.txt"} {
		s.write(".github/public-text/"+f, own(f))
	}
	var hashed []string
	for _, h := range [][3]string{{"person", "-", "Zorvath"}, {"host", "i", "quillon.example.net"}, {"repo", "-", "acme-vault"},
		{"channel", "i", "#quill-"}, {"stack", "i", "blue-rig"}} {
		hashed = append(hashed, s.run(0, "--hash", h[0], h[1], h[2]))
	}
	// The internal documents' file names are real, so the list is the
	// repository's own and this file never spells them. Matching by hash is
	// tested with made-up names.
	docs := regexp.MustCompile(`(?m)^internal-doc:.*$`).FindAllString(own("hashed.txt"), -1)
	if len(docs) == 0 {
		t.Fatal("hashed.txt has no internal-doc lines")
	}
	s.write(".github/public-text/hashed.txt", strings.Join(append(hashed, docs...), "\n")+"\n")
	return s
}

func (s *scratch) write(name, body string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(s.dir, name)), 0o750); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(body), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *scratch) read(name string) string {
	s.t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(raw)
}

func (s *scratch) git(args ...string) string {
	s.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir, cmd.Env = s.dir, testutil.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s *scratch) track(paths ...string) {
	s.t.Helper()
	s.git(append([]string{"add", "--"}, paths...)...)
}

// exec runs name in dir with env added, and returns its exit code, keeping
// what it printed in s.out.
func (s *scratch) exec(dir string, env []string, name string, args ...string) int {
	s.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(testutil.GitEnv(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "CI", "GITHUB_ACTIONS", "GITHUB_ACTOR", "GITHUB_EVENT_NAME", "GITHUB_EVENT_PATH", "PUBLIC_TEXT_PRIVATE_WORDS", "PUBLIC_TEXT_PRIVATE_WORDS_FILE":
			return true
		}
		return false
	})
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	s.out = string(out)
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode()
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return 0
}

// expect runs the check in the scratch repository and fails unless it exits
// want.
func (s *scratch) expect(want int, label string, args ...string) {
	s.t.Helper()
	s.expectEnv(want, label, nil, args...)
}

func (s *scratch) expectEnv(want int, label string, env []string, args ...string) {
	s.t.Helper()
	if got := s.exec(s.dir, env, s.bin, args...); got != want {
		s.t.Fatalf("%s: exit %d, want %d\n%s", label, got, want, s.out)
	}
}

func (s *scratch) run(want int, args ...string) string {
	s.t.Helper()
	s.expect(want, strings.Join(args, " "), args...)
	return strings.TrimSpace(s.out)
}

func (s *scratch) printed(label, pattern string) {
	s.t.Helper()
	if !regexp.MustCompile(`(?m)` + pattern).MatchString(s.out) {
		s.t.Fatalf("%s: the report doesn't match %s\n%s", label, pattern, s.out)
	}
}

func TestPublicTextScansDanglingSymlinkTarget(t *testing.T) {
	s := newScratch(t)
	const name = "dangling"
	deniedURL := "https://docs." + "google.com/private"
	if err := os.Symlink(deniedURL, filepath.Join(s.dir, name)); err != nil {
		t.Fatal(err)
	}
	s.track(name)
	s.expect(1, "a denylisted URL in a dangling symlink target")
	s.printed("the symlink target hit", "^"+name+":1:docs."+"google.com$")
}

func TestPublicTextScansTextAfterNUL(t *testing.T) {
	s := newScratch(t)
	const name = "nul.md"
	deniedURL := "https://docs." + "google.com/private"
	s.write(name, "0123456789\x00"+deniedURL+"\n")
	s.track(name)
	s.expect(1, "a denylisted URL after a NUL byte")
	s.printed("the post-NUL hit", "^"+name+":1:docs."+"google.com$")
}

func TestPublicTextScansEveryNewlineConvention(t *testing.T) {
	t.Parallel()
	const pattern = "^Forbidden example$"
	for name, newline := range map[string]string{
		"LF":                "\n",
		"CRLF":              "\r\n",
		"CR":                "\r",
		"vertical tab":      "\v",
		"form feed":         "\f",
		"file separator":    "\x1c",
		"group separator":   "\x1d",
		"record separator":  "\x1e",
		"next line":         "\u0085",
		"line separator":    "\u2028",
		"paragraph divider": "\u2029",
	} {
		t.Run(name, func(t *testing.T) {
			rep := &report{hits: map[string][]hit{}, rule: map[string][2]string{}}
			r := publictext.Rules{}
			rules := []publictext.Rule{{Name: "forbidden", Pattern: pattern, Regexp: regexp.MustCompile(pattern)}}
			rep.scan(r, "planted.md", []byte("Forbidden example"+newline+"Forbidden example\nExample ŅForbidden example"), rules, false)
			hits := rep.hits["forbidden\x00"+pattern]
			if len(hits) != 2 || hits[0].line != 1 || hits[1].line != 2 {
				t.Fatalf("hits = %+v, want the anchored text on lines one and two", hits)
			}
		})
	}
}

func TestPublicTextAllowsOnlyTheExactQualifiedToken(t *testing.T) {
	s := newScratch(t)
	s.write(publictext.AllowFile, s.read(publictext.AllowFile)+`^spec\.yaml$:^acme-vault\.example/gpu$`+"\n")
	const qualified = "acme-vault.example/gpu"
	s.write("spec.yaml", "example: "+qualified+"\n")
	s.track("spec.yaml", ".github")
	s.expect(0, "the qualified token at the allowed path")

	s.write("spec.yaml", "example: "+qualified+" acme-vault\n")
	s.expect(1, "the same hashed word outside the qualified token on the same line")
	s.printed("only the standalone word is reported", `^== repo \(1 hits\)`)

	s.write("spec.yaml", "example: "+qualified+"/other\n")
	s.expect(1, "the qualified token inside a longer name")

	s.write("spec.yaml", "example: "+qualified+"\n")
	s.write("other.yaml", "example: "+qualified+"\n")
	s.track("other.yaml")
	s.expect(1, "the qualified token at a different path")
	s.printed("only the other path is reported", `^other\.yaml:1:acme-vault$`)
}

func TestPublicTextPrivateWords(t *testing.T) {
	s := newScratch(t)
	const word = "zz-private-word-test"
	const fileWord = "zz-private-file.test"
	const page = "notes.md"
	s.write(publictext.AllowFile, s.read(publictext.AllowFile)+`^notes\.md$:.`+"\n")
	s.write(page, "Updated the client.\n")
	s.track(page, ".github")
	s.git("commit", "-qm", "Add the clean files")

	listPath := filepath.Join(t.TempDir(), "words.txt")
	if err := os.WriteFile(listPath, []byte(fileWord+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileEnv := []string{"PUBLIC_TEXT_PRIVATE_WORDS_FILE=" + listPath}
	inline := "PUBLIC_TEXT_PRIVATE_WORDS=" + word + "\nzz-another-private-test\n"
	s.write(page, fileWord+"\n")
	s.expect(0, "the local word file is optional")
	s.expectEnv(1, "words loaded from a local file", fileEnv)
	s.printed("the file and rule", `^notes\.md:1:private-word$`)
	s.expectEnv(0, "the environment takes precedence over the file", append(fileEnv, inline))
	s.write(page, "x"+word+"\n"+word+"_suffix\n"+strings.ReplaceAll(fileWord, ".", "X")+"\n")
	s.expectEnv(0, "a substring of a word doesn't match", []string{inline})
	s.expectEnv(0, "periods in the list are literal", fileEnv)
	s.write(page, "See https://example.com/team/"+strings.ToUpper(word)+".git\n")
	s.expectEnv(1, "a private word in a tracked file with an allowlist entry", []string{inline, "GITHUB_ACTIONS=true"})
	s.printed("the file and rule", `^notes\.md:1:private-word$`)
	s.printed("the workflow annotation", `^::error file=notes\.md,line=1::private-word$`)
	assertPrivateWordHidden(t, s.out, word)

	line := "Component: " + word
	exact := `^notes\.md$:^Component: \x7az-private-word-test$` + "\n"
	s.write(publictext.AllowFile, s.read(publictext.AllowFile)+exact)
	s.write(page, line+"\n")
	s.expectEnv(0, "one exact vendor line at its approved path", []string{inline})
	s.write(page, line+" elsewhere\n")
	s.expectEnv(1, "similar text at the same path", []string{inline})
	s.write(page, "Updated the client.\n")
	s.write("other.md", line+"\n")
	s.track("other.md")
	s.expectEnv(1, "the same line in another file", []string{inline})
	s.write("other.md", "Updated the client.\n")

	hash := s.run(0, "--hash", "repo", "i", word)
	s.write(hashedRulesFile, s.read(hashedRulesFile)+hash+"\n")
	s.git("commit", "-q", "--allow-empty", "-m", "Update the client", "-m", "Synced with "+word+".")
	s.expectEnv(1, "a private word in a commit message", []string{inline, "GITHUB_ACTIONS=true"}, "--commits", "HEAD~1..HEAD")
	s.printed("the matching commit and rule", `^commit [0-9a-f]{12}:3:private-word$`)
	s.printed("the workflow annotation", `^::error title=public text::commit [0-9a-f]{12}:3:private-word$`)
	assertPrivateWordHidden(t, s.out, word)
}

func assertPrivateWordHidden(t *testing.T, output, word string) {
	t.Helper()
	if strings.Contains(strings.ToLower(output), word) {
		t.Fatalf("the private match appeared in the output:\n%s", output)
	}
}

func TestPublicTextHashesInCI(t *testing.T) {
	s := newScratch(t)
	const word = "zz-private-repo-test"
	hash := s.run(0, "--hash", publictext.PrivateRepoRule, "i", word)
	s.write(hashedRulesFile, s.read(hashedRulesFile)+hash+"\n")
	s.write("page.md", "A plain line.\n")
	s.track("page.md", ".github")

	for _, tt := range []struct {
		name, event, actor string
		headRepo           int
	}{
		{name: "same repository", event: "pull_request", actor: "contributor", headRepo: 1},
		{name: "fork", event: "pull_request", actor: "contributor", headRepo: 2},
		{name: "Dependabot", event: "pull_request", actor: "dependabot[bot]", headRepo: 1},
		{name: "push", event: "push", actor: "contributor"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := *s
			s.t = t
			const event = "event.json"
			s.write(event, fmt.Sprintf(`{"pull_request":{"head":{"repo":{"id":%d}},"base":{"repo":{"id":1}}}}`, tt.headRepo))
			env := []string{
				"CI=true",
				"GITHUB_ACTIONS=true",
				"GITHUB_ACTOR=" + tt.actor,
				"GITHUB_EVENT_NAME=" + tt.event,
				"GITHUB_EVENT_PATH=" + filepath.Join(s.dir, event),
			}
			s.write("page.md", "A plain line.\n")
			s.expectEnv(0, "a clean tree without an optional word list", env)
			s.write("page.md", strings.ToUpper(word)+"\n")
			s.expectEnv(1, "a hashed name without an optional word list", env)
			s.printed("the file and rule", `^page\.md:1:private-repo$`)
			s.printed("the workflow annotation", `^::error file=page\.md,line=1::private-repo$`)
			assertPrivateWordHidden(t, s.out, word)
		})
	}
}

func TestPublicTextAllowsExactHashedPrivateRepoLine(t *testing.T) {
	s := newScratch(t)
	const word = "zz-private-repo-test"
	const line = "Component: " + word
	hash := s.run(0, "--hash", publictext.PrivateRepoRule, "i", word)
	s.write(hashedRulesFile, s.read(hashedRulesFile)+hash+"\n")
	s.write(publictext.AllowFile, s.read(publictext.AllowFile)+`^vendor\.yaml$:^Component: \x7az-private-repo-test$`+"\n")
	s.write("vendor.yaml", line+"\n")
	s.track("vendor.yaml", ".github")
	s.expect(0, "the exact line at the allowed path")

	s.write("vendor.yaml", line+" elsewhere\n")
	s.expect(1, "a different line at the allowed path")
	s.write("vendor.yaml", line+"\n")
	s.write("other.yaml", line+"\n")
	s.track("other.yaml")
	s.expect(1, "the same line at a different path")
	s.printed("the other path", `^other\.yaml:1:private-repo$`)
}

func TestPublicText(t *testing.T) {
	s := newScratch(t)
	ticket := fmt.Sprintf("%s-%s", "ABC", "123")
	editor := "Cur" + "sor"

	s.write("clean.md", "A plain line.\n")
	s.track("clean.md", ".github")
	s.expect(0, "a clean tree")

	s.write("planted.md", fmt.Sprintf("See %s for why.\n", ticket))
	s.track("planted.md")
	s.expect(1, "a planted ticket key")
	s.printed("the hit's place", "^planted.md:1:"+ticket+"$")
	s.printed("the rule", `^== ticket \(1 hits\)`)

	// Each way the internal documents get named in prose: any case and joiner.
	doc, items := "mistakes", "items"
	for _, form := range []string{doc + " log", doc + "-log", "M" + doc[1:] + " Log", doc[:len(doc)-1] + " log", doc + "_log",
		"open " + items + " file", "open-" + items + " file"} {
		s.write("planted.md", fmt.Sprintf("Why this test exists (see the %s).\n", form))
		s.track("planted.md")
		s.expect(1, "a planted internal document name: "+form)
		s.printed(form, `^== internal-doc \(1 hits\)`)
	}

	s.write("planted.md", "Hashed with SHA-256, mailed from noreply@example.com.\n")
	s.track("planted.md")
	s.expect(0, "allowlisted standards and addresses")

	// An allowlist line is a path and a match together: the API's pagination
	// field is allowed in its own file and nowhere else.
	s.write("internal/provider/cluster_events.go", fmt.Sprintf("type Page struct { %s string }\n", editor))
	s.track("internal/provider/cluster_events.go")
	s.expect(0, "an allowlisted match in its own file")
	s.write("internal/provider/other.go", fmt.Sprintf("type Page struct { %s string }\n", editor))
	s.track("internal/provider/other.go")
	s.expect(1, "the same match in another file")
	s.git("rm", "-q", "--cached", "internal/provider/other.go")

	// Platform detail: requirement ids, measured run times and a test machine
	// type. The machine type is allowed in the API's own spec only.
	machine := "GB" + "300"
	for _, planted := range []string{"Tracked as R" + "12.", "It took 1 hour " + "50 minutes.", "A " + machine + " host.", "As measured on " + "2026-10-08."} {
		s.write("planted.md", planted+"\n")
		s.track("planted.md")
		s.expect(1, "planted platform detail: "+planted)
	}
	s.write("internal/k0rdent/spec/openapi.yaml", "- "+machine+"\n")
	s.write("planted.md", "Fixed.\n")
	s.track("planted.md", "internal/k0rdent/spec/openapi.yaml")
	s.expect(0, "the machine type in the API's spec")

	// hashed.txt: a name as a word, a host under another subdomain, a
	// repository name with a suffix, a name after a prefix, a "#name-"
	// prefix, a name inside a longer word, and a name in another case. The
	// hit names the rule, never the hash.
	for _, planted := range []string{"Ask Zorvath.", "See https://ci.quillon.example.net/x.", "From acme-vault-2.",
		"reviewed-by-Zorvath.", "In #quill-ops.", "Cloned my-acme-vault-fork.", "Run on BLUE-RIG."} {
		s.write("planted.md", planted+"\n")
		s.track("planted.md")
		s.expect(1, "a hashed name: "+planted)
	}
	s.printed("the hashed rule", `^== stack \(1 hits\)`)
	s.write("planted.md", "Zorvathian, acmevault and quillon.example.org.\n")
	s.track("planted.md")
	s.expect(0, "words that only contain a hashed name")
	sum := func(w string) string { h := sha256.Sum256([]byte(w)); return hex.EncodeToString(h[:]) }
	if got, want := s.run(0, "--hash", "person", "-", "Zorvath"), "person:-:"+sum("Zorvath"); got != want {
		t.Errorf("--hash printed %q, want %q", got, want)
	}
	if got, want := s.run(0, "--hash", "host", "i", "QUILLON.example.net"), "host:i:"+sum("quillon.example.net"); got != want {
		t.Errorf("--hash with i printed %q, want the word hashed lowercased, %q", got, want)
	}
	s.expect(2, "--hash with a five-part name", "--hash", "host", "i", "a.b.c.d.e")
	s.expect(2, "--hash with a flag that isn't i or -", "--hash", "host", "x", "word")

	// Named files only.
	s.write("planted.md", fmt.Sprintf("See %s.\n", ticket))
	s.track("planted.md")
	s.expect(0, "a named clean file beside a dirty one", "clean.md")
	s.expect(1, "a named dirty file", "planted.md")

	// --staged reads the index, not the disk.
	s.write("planted.md", "Fixed.\n")
	s.expect(1, "--staged with the hit still staged", "--staged")
	s.track("planted.md")
	s.write("planted.md", fmt.Sprintf("See %s.\n", ticket))
	s.expect(0, "--staged with the hit only on disk", "--staged")
	s.git("checkout", "-q", "--", "planted.md")

	// Pull request text, which CI scans beside the files. The report names the
	// source and line.
	title, body := filepath.Join(s.dir, "title"), filepath.Join(s.dir, "body")
	s.write("title", "Fix the plan\n")
	s.expect(0, "a clean title", "--text", "title", title)
	s.write("title", "Ask Zorvath\n")
	s.expect(1, "a hashed name in a title", "--text", "title", title)
	s.printed("the title's line", "^title:1:Zorvath$")
	s.write("body", fmt.Sprintf("One.\n\nSee %s.\n", ticket))
	s.expect(1, "a ticket key in a body", "--text", "body", body)
	s.printed("the body's line", "^body:3:"+ticket+"$")
	s.expectEnv(1, "a hit annotated in CI", []string{"GITHUB_ACTIONS=true"}, "--text", "body", body)
	s.printed("the annotation", "^::error title=public text::rule ticket matched \""+ticket+"\" in body line 3$")
	s.write("body", "")
	s.expect(0, "an empty body", "--text", "body", body)
	s.write("body", "Hashed with SHA-256.\n")
	s.expect(0, "allowlisted text in a body", "--text", "body", body)
	// A hit's text can't become a workflow command, or color the log.
	account := "1234567890" + "12"
	s.write("body", fmt.Sprintf("aws ##[add-mask] %s\naws \033[m %s\naws cost %% of %s\n", account, account, account))
	s.expectEnv(1, "a hit that looks like a workflow command", []string{"GITHUB_ACTIONS=true"}, "--text", "body", body)
	if strings.Contains(s.out, "##[") || strings.Contains(s.out, "\033") {
		t.Fatalf("the report prints a hit's ##[ or escape character as it is\n%s", s.out)
	}
	s.printed("the annotation's %", `^::error title=public text::.*cost %25 of`)
	s.write("title", "Fix the plan\n")
	if got := s.exec(filepath.Join(s.dir, "internal"), nil, s.bin, "--text", "title", "../title"); got != 0 {
		t.Fatalf("--text with a path relative to a subdirectory: exit %d, want 0\n%s", got, s.out)
	}

	// Commit messages over a range.
	s.git("commit", "-q", "-m", "Add the clean files")
	base := s.git("rev-parse", "HEAD")
	s.git("commit", "-q", "--allow-empty", "-m", "Fix the plan", "-m", "Reviewed by Zorvath.")
	hit := s.git("rev-parse", "--short=12", "HEAD")
	s.git("commit", "-q", "--allow-empty", "-m", "Fix the docs")
	s.expect(1, "a hashed name in a commit message", "--commits", base+"..HEAD")
	s.printed("the commit and line", "^commit "+hit+":3:Zorvath$")
	s.expect(0, "a clean commit message", "--commits", "HEAD~1..HEAD")
	s.write("title", "Ask Zorvath\n")
	s.expect(1, "commits and text together", "--commits", "HEAD~1..HEAD", "--text", "title", title,
		"--text", "body", filepath.Join(s.dir, "clean.md"), "--commits", "HEAD~1..HEAD")
	s.printed("--text after --commits", "^title:1:Zorvath$")
	// Dependabot signs its commits off with this address, and Go advisory
	// ids look like ticket keys.
	s.git("commit", "-q", "--allow-empty", "-m", "Bump a module", "-m", "Fixes GO-2026-1234.",
		"-m", "Signed-off-by: dependabot[bot] <support@"+"github.com>")
	s.expect(0, "Dependabot's sign-off and a Go advisory id", "--commits", "HEAD~1..HEAD")
	s.write("body", s.git("log", "-1", "--format=%B")+"\n")
	s.expect(1, "Dependabot's address outside a commit", "--text", "body", body)

	// Each commit's author and committer, under the ai-tool rule only: a
	// tool's name or address is a hit, and a person's name and address aren't.
	aiName, aiMail := "Cla"+"ude", "noreply@"+"anthro"+"pic.com"
	s.git("-c", "user.name="+aiName, "-c", "user.email="+aiMail, "commit", "-q", "--allow-empty", "-m", "Link the registry pages")
	hit = s.git("rev-parse", "--short=12", "HEAD")
	s.expect(1, "a tool as a commit's author", "--commits", "HEAD~1..HEAD")
	s.printed("the commit's author", "^commit "+hit+" author:1:"+aiName+"$")
	committer := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "-q", "--allow-empty", "-m", "Fix the docs")
	committer.Dir = s.dir
	committer.Env = testutil.GitEnv("GIT_COMMITTER_NAME="+aiName, "GIT_COMMITTER_EMAIL="+aiMail)
	if out, err := committer.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	hit = s.git("rev-parse", "--short=12", "HEAD")
	s.expect(1, "a tool as a commit's committer", "--commits", "HEAD~1..HEAD")
	s.printed("the commit's committer", "^commit "+hit+" committer:1:"+aiName+"$")
	if strings.Contains(s.out, "commit "+hit+" author:") {
		t.Fatalf("a person as the author was reported\n%s", s.out)
	}
	s.git("-c", "user.name=Zorvath", "-c", "user.email=zorvath@quill"+"mail.net", "commit", "-q", "--allow-empty", "-m", "Fix the plan")
	s.expect(0, "a person's name and address as the author", "--commits", "HEAD~1..HEAD")
	deny := s.read(".github/public-text/denylist.txt")
	s.write(".github/public-text/denylist.txt", regexp.MustCompile(`(?m)^ai-tool:.*\n`).ReplaceAllString(deny, ""))
	s.expect(2, "--commits with no ai-tool rule to check authors against", "--commits", "HEAD~1..HEAD")
	s.write(".github/public-text/denylist.txt", deny)

	t.Run("pr-text.yml's step", func(t *testing.T) { prTextStep(t, s, aiName, aiMail) })

	// Can't run is never clean.
	s.expect(2, "a range git can't read", "--commits", "nothing..HEAD")
	s.expect(2, "--text without a file", "--text", "title")
	s.expect(2, "--text naming a missing file", "--text", "title", filepath.Join(s.dir, "missing"))
	s.expect(2, "--commits beside --staged", "--commits", "HEAD~1..HEAD", "--staged")
	s.expect(2, "--staged with a file", "--staged", "clean.md")
	s.expect(2, "an untracked file named", "not-tracked.md")
	s.write(".github/public-text/denylist.txt", deny+"broken:-:(\n")
	s.expect(2, "a deny-list rule that doesn't compile")
	s.write(".github/public-text/denylist.txt", "no flags here\n")
	s.expect(2, "a deny-list line without NAME:FLAGS:REGEX")
	s.write(".github/public-text/denylist.txt", deny)
	hashed := s.read(".github/public-text/hashed.txt")
	s.write(".github/public-text/hashed.txt", hashed+"person:-:not-a-hash\n")
	s.expect(2, "a hashed.txt line without a SHA-256")
	s.write(".github/public-text/hashed.txt", hashed)
	allowList := s.read(".github/public-text/allowlist.txt")
	if err := os.Remove(filepath.Join(s.dir, ".github/public-text/allowlist.txt")); err != nil {
		t.Fatal(err)
	}
	s.expect(2, "a missing allowlist")
	s.write(".github/public-text/allowlist.txt", allowList)

	t.Run("hooks", func(t *testing.T) { hooks(t, s, ticket) })
}

// prTextStep runs pr-text.yml's step as written, on a merge commit like CI's
// checkout, with this build in place of `go run`. Text run as a command would
// print the machine type, a hit.
func prTextStep(t *testing.T, s *scratch, aiName, aiMail string) {
	workflow, err := os.ReadFile(filepath.Join(s.repo, ".github", "workflows", "pr-text.yml"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?m)^        run: \|\n((?:          .*\n|\n)+)`).FindStringSubmatch(string(workflow))
	if block == nil {
		t.Fatal("no run block in pr-text.yml")
	}
	const command = "go run ./internal/tools/publictext"
	if !strings.Contains(block[1], command) {
		t.Fatalf("pr-text.yml's step doesn't run %s", command)
	}
	step := strings.ReplaceAll(regexp.MustCompile(`(?m)^          `).ReplaceAllString(block[1], ""), command, s.bin)
	s.write("step.sh", step)
	runner := filepath.Join(s.dir, "runner")
	if err := os.MkdirAll(runner, 0o750); err != nil {
		t.Fatal(err)
	}
	pr := func(branch, message string) {
		s.git("checkout", "-q", "-b", branch)
		s.git("commit", "-q", "--allow-empty", "-m", message)
		s.git("checkout", "-q", "-")
		s.git("merge", "-q", "--no-ff", "--no-edit", branch)
	}
	// run runs the step with an event whose title and body are these, where
	// a nil body is no description.
	run := func(want int, label, title string, body *string) {
		t.Helper()
		event, err := json.Marshal(map[string]any{"pull_request": map[string]any{"title": title, "body": body}})
		if err != nil {
			t.Fatal(err)
		}
		s.write("event.json", string(event))
		if got := s.exec(s.dir, []string{"GITHUB_EVENT_PATH=" + filepath.Join(s.dir, "event.json"), "RUNNER_TEMP=" + runner},
			"bash", "-e", "step.sh"); got != want {
			t.Fatalf("the workflow step, %s: exit %d, want %d\n%s", label, got, want, s.out)
		}
	}
	text := func(s string) *string { return &s }
	pr("clean-pr", "Fix the tests")
	run(0, "a clean pull request after a hit on its base", "Fix the tests", nil)
	shell := `"a" 'b'; ` + "`printf GB%s 300`" + ` $(printf GB%s 300) $(touch pwned; echo injected)`
	run(0, "quotes, a semicolon, a backtick and a command substitution", shell, &shell)
	if _, err := os.Stat(filepath.Join(s.dir, "pwned")); err == nil {
		t.Fatal("the workflow step ran the title as a command")
	}
	run(1, "a hashed name in the title", "Ask Zorvath", text(""))
	s.printed("the title", "^title:1:Zorvath$")
	run(1, "a hashed name in the description", "Fix the tests", text("One.\nAsk Zorvath."))
	s.printed("the description", "^body:2:Zorvath$")
	pr("named-pr", "Thanks Zorvath")
	run(1, "a hashed name in a commit message", "Fix the tests", nil)
	s.printed("the commit", "^commit [0-9a-f]{12}:1:Zorvath$")
	// A tool's commit, squash-merged, would put its name on main as a
	// co-author.
	s.git("checkout", "-q", "-b", "tool-pr")
	s.git("-c", "user.name="+aiName, "-c", "user.email="+aiMail, "commit", "-q", "--allow-empty", "-m", "Fix the tests")
	s.git("checkout", "-q", "-")
	s.git("merge", "-q", "--no-ff", "--no-edit", "tool-pr")
	run(1, "a tool as the author of a pull request's commit", "Fix the tests", nil)
	s.printed("the commit's author", "^commit [0-9a-f]{12} author:1:"+aiName+"$")
}

// hooks runs scripts/hooks from this repository on commits to the scratch
// one: commit-msg refuses a hit in the message, but not one in git's comments
// or in the diff `commit -v` shows below them, and pre-commit passes the
// check's exit code on.
func hooks(t *testing.T, s *scratch, ticket string) {
	dir := filepath.Join(s.dir, "hooks")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	s.write("hooks/commit-msg", fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", filepath.Join(s.repo, "scripts", "hooks", "commit-msg")))
	if err := os.Chmod(filepath.Join(dir, "commit-msg"), 0o700); err != nil {
		t.Fatal(err)
	}
	commit := func(env []string, args ...string) int {
		t.Helper()
		return s.exec(s.dir, env, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + dir, "commit", "-q"}, args...)...)
	}
	s.write("named.md", "Ask Zorvath.\n")
	s.track("named.md")
	if got := commit(nil, "-m", "Add a file"); got != 0 {
		t.Fatalf("the commit-msg hook refused a clean message: exit %d\n%s", got, s.out)
	}
	if got := commit(nil, "--allow-empty", "-m", "Fix the plan", "-m", "Ask Zorvath."); got == 0 {
		t.Fatal("the commit-msg hook let a hashed name in a message through")
	}
	s.printed("the commit-msg hook", "^commit message:3:Zorvath$")
	s.write("named.md", "Fixed.\n")
	s.track("named.md")
	editor := `GIT_EDITOR=sed -i.bak -e '1s/^/Fix the plan/' -e '2s/^/# Zorvath /' -e '$s/$/ Zorvath/'`
	if got := commit([]string{editor}, "-v"); got != 0 {
		t.Fatalf("the commit-msg hook read git's comments or the diff: exit %d, want 0\n%s", got, s.out)
	}

	s.write("planted.md", fmt.Sprintf("See %s.\n", ticket))
	s.track("planted.md")
	if got := s.exec(s.dir, nil, filepath.Join(s.repo, "scripts", "hooks", "pre-commit")); got != 1 {
		t.Fatalf("the pre-commit hook exited %d on a staged hit, want 1\n%s", got, s.out)
	}
}

// A company's name is refused however it's written, so every "deal" rule in
// the repository's own hashed.txt hashes the word lowercased.
func TestDealNamesMatchInAnyCase(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", hashedRulesFile))
	if err != nil {
		t.Fatal(err)
	}
	deals := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "deal:") {
			continue
		}
		deals++
		if !strings.HasPrefix(line, "deal:i:") {
			t.Errorf("hashed.txt line %q matches one spelling only; hash it with the i flag", line)
		}
	}
	if deals == 0 {
		t.Fatal("hashed.txt has no deal lines")
	}
}
