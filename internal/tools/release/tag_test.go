package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

// testGit runs git in dir with nothing from the user's config and nothing in
// the background: the long history below would start gc or maintenance after
// a clone, and it would rewrite a repository while the next case reads it.
func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = testutil.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// fakeGitHub answers gh api from what a case put in it, or fails like an
// API error.
type fakeGitHub struct {
	rules                 string
	releases              string
	pulls                 map[string]string // by commit
	reviews               map[string]string // by pull request number
	commits               map[string]string // by pull request number
	permissions           map[string]string
	permissionErrors      map[string]error
	emptyPermissionBodies map[string]bool
	permissionCalls       map[string]int
	pullCalls             []string
	// commitsDown fails only the pull request commits call.
	commitsDown     bool
	permissionsDown bool
	down            bool
}

func (f *fakeGitHub) gh(args ...string) ([]byte, error) {
	if f.down {
		return nil, errors.New("gh: HTTP 502")
	}
	if len(args) < 2 || args[0] != "api" {
		return nil, fmt.Errorf("unexpected gh %v", args)
	}
	path := args[len(args)-1]
	switch {
	case strings.Contains(path, "/rules/branches/"):
		return []byte(f.rules), nil
	case strings.Contains(path, "/releases?"):
		return []byte(cmpOr(f.releases, "[]")), nil
	case strings.HasSuffix(path, "/pulls") && strings.Contains(path, "/commits/"):
		sha := filepath.Base(strings.TrimSuffix(path, "/pulls"))
		f.pullCalls = append(f.pullCalls, sha)
		return []byte(cmpOr(f.pulls[sha], "[]")), nil
	case strings.HasSuffix(path, "/commits") && strings.Contains(path, "/pulls/"):
		if f.commitsDown {
			return nil, errors.New("gh: HTTP 502")
		}
		n := filepath.Base(strings.TrimSuffix(path, "/commits"))
		return []byte(cmpOr(f.commits[n], "[]") + "\n[]"), nil
	case strings.HasSuffix(path, "/reviews"):
		// Two pages, the way gh --paginate prints them.
		n := filepath.Base(strings.TrimSuffix(path, "/reviews"))
		return []byte(cmpOr(f.reviews[n], "[]") + "\n[]"), nil
	case strings.HasSuffix(path, "/permission") && strings.Contains(path, "/collaborators/"):
		if f.permissionsDown {
			return nil, errors.New("gh: HTTP 403")
		}
		login := filepath.Base(strings.TrimSuffix(path, "/permission"))
		if f.permissionCalls == nil {
			f.permissionCalls = map[string]int{}
		}
		f.permissionCalls[login]++
		if err := f.permissionErrors[login]; err != nil {
			return nil, err
		}
		if f.emptyPermissionBodies[login] {
			return []byte{}, nil
		}
		return []byte(cmpOr(f.permissions[login], `{"permission":"none","role_name":"none"}`)), nil
	}
	return nil, fmt.Errorf("unexpected path %s", path)
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

const fullRules = `[{"type":"deletion"},{"type":"non_fast_forward"},{"type":"required_signatures"},
  {"type":"pull_request","parameters":{"required_approving_review_count":1}},
  {"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"CI"}]}}]`

func withoutRule(t *testing.T, rule string) string {
	t.Helper()
	var rules []map[string]any
	if err := json.Unmarshal([]byte(fullRules), &rules); err != nil {
		t.Fatal(err)
	}
	var kept []map[string]any
	for _, r := range rules {
		if r["type"] != rule {
			kept = append(kept, r)
		}
	}
	out, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The tag validation release-dispatch.yml runs, against a throwaway
// repository and a stand-in for GitHub. Each check has to refuse what it is
// for, and fail closed when GitHub doesn't answer.
func TestTagValidation(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	origin := filepath.Join(work, "origin")
	testGit(t, work, "init", "-q", "-b", "main", origin)

	seedTagValidationHistory(t, origin)
	g := func(args ...string) string { t.Helper(); return testGit(t, origin, args...) }
	g("reset", "-q", "--hard", "main")

	g("checkout", "-q", "-b", "feature")
	g("commit", "-q", "--allow-empty", "-m", "feature")
	feature := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")
	g("merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	g("tag", "-a", "-m", "release v0.1.0", "v0.1.0")

	g("checkout", "-q", "-b", "release-v0.1.x")
	g("checkout", "-q", "-b", "backport")
	g("commit", "-q", "--allow-empty", "-m", "fix")
	g("checkout", "-q", "release-v0.1.x")
	g("merge", "-q", "--no-ff", "-m", "merge backport", "backport")
	merged := g("rev-parse", "HEAD")
	g("tag", "-a", "-m", "release", "v0.1.1")
	g("commit", "-q", "--allow-empty", "-m", "pushed straight to the branch")
	g("tag", "-a", "-m", "release", "v0.1.2")
	g("tag", "-a", "-m", "release", "v0.2.0", merged)

	// A release branch cut from inside a merged feature branch, not from main.
	g("checkout", "-q", "-b", "release-v0.3.x", feature)
	g("checkout", "-q", "-b", "backport3")
	g("commit", "-q", "--allow-empty", "-m", "fix3")
	g("checkout", "-q", "release-v0.3.x")
	g("merge", "-q", "--no-ff", "-m", "merge backport3", "backport3")
	offMain := g("rev-parse", "HEAD")
	g("tag", "-a", "-m", "release", "v0.3.1")

	// A backport the way this repository lands one: a pull request of two
	// cherry-picks, pushed to the release branch by fast-forward, so the
	// branch holds both commits and only the second is the pull request's
	// head. Then a commit pushed straight to the branch.
	g("checkout", "-q", "-b", "release-v0.4.x", "v0.1.0")
	g("commit", "-q", "--allow-empty", "-m", "pick 1")
	pick1 := g("rev-parse", "HEAD")
	g("commit", "-q", "--allow-empty", "-m", "pick 2")
	pick2 := g("rev-parse", "HEAD")
	g("tag", "-a", "-m", "release", "v0.4.0", pick1)
	g("tag", "-a", "-m", "release", "v0.4.1")
	g("commit", "-q", "--allow-empty", "-m", "pushed straight to the branch")
	straight := g("rev-parse", "HEAD")
	g("tag", "-a", "-m", "release", "v0.4.2")
	// A later head of the backport that never reached the branch.
	g("checkout", "-q", "-b", "backport4", pick2)
	g("commit", "-q", "--allow-empty", "-m", "pick 3")
	unlanded := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")

	// The typo from RELEASE.md's major gate: v1.0.0-rc.1 pushed for
	// v0.1.0-rc.1. Tags can't be deleted, so it stays on main forever.
	g("commit", "-q", "--allow-empty", "-m", "mistyped candidate")
	g("tag", "-a", "-m", "release", "v1.0.0-rc.1")
	g("commit", "-q", "--allow-empty", "-m", "the real v1")
	g("tag", "-a", "-m", "release", "v1.0.0")

	// prMerge is a pull request by "author", number 7, whose head h2 merged
	// into branch as sha, approved by approver at approvedHead.
	prMerge := func(f *fakeGitHub, branch, sha, approver, approvedHead string) {
		f.pulls[sha] = fmt.Sprintf(`[{"number":7,"user":{"login":"author"},"merged_at":"2026-01-01T00:00:00Z","base":{"ref":%q},"merge_commit_sha":%q,"head":{"sha":"h2"}}]`, branch, sha)
		f.reviews["7"] = fmt.Sprintf(`[{"state":"COMMENTED","user":{"login":"someone"},"commit_id":"h2"},{"state":"APPROVED","user":{"login":%q},"commit_id":%q}]`, approver, approvedHead)
	}
	// prFastForward is pull request 9 by "author", holding pick1 and pick2,
	// merged into release-v0.4.x when its head landed by fast-forward, and
	// approved by approver at approvedHead.
	prFastForward := func(f *fakeGitHub, head, approver, approvedHead string, merged bool, commits ...string) {
		mergedAt := "null"
		if merged {
			mergedAt = `"2026-01-01T00:00:00Z"`
		}
		pull := fmt.Sprintf(`[{"number":9,"user":{"login":"author"},"merged_at":%s,"base":{"ref":"release-v0.4.x"},"merge_commit_sha":%q,"head":{"sha":%q}}]`, mergedAt, head, head)
		f.pulls[pick1], f.pulls[pick2] = pull, pull
		var list []string
		for _, c := range commits {
			list = append(list, fmt.Sprintf(`{"sha":%q}`, c))
		}
		f.commits["9"] = "[" + strings.Join(list, ",") + "]"
		f.reviews["9"] = fmt.Sprintf(`[{"state":"APPROVED","user":{"login":%q},"commit_id":%q}]`, approver, approvedHead)
	}
	reset := func() *fakeGitHub {
		f := &fakeGitHub{rules: fullRules, pulls: map[string]string{}, reviews: map[string]string{}, commits: map[string]string{},
			permissions: map[string]string{
				"reviewer": `{"permission":"write","role_name":"write"}`,
				"other":    `{"permission":"write","role_name":"write"}`,
			}, permissionErrors: map[string]error{}, emptyPermissionBodies: map[string]bool{}, permissionCalls: map[string]int{}}
		prMerge(f, "release-v0.1.x", merged, "reviewer", "h2")
		prMerge(f, "release-v0.3.x", offMain, "reviewer", "h2")
		prFastForward(f, pick2, "reviewer", pick2, true, pick1, pick2)
		return f
	}
	// validate clones origin fresh and runs the validation in the clone. The
	// workflow's checkout keeps no credentials, so it must work from what the
	// checkout fetched: an origin that can't be reached makes any fetch fail
	// the case.
	validateFrom := func(src string, f *fakeGitHub, tag string) (int, string) {
		t.Helper()
		clone := filepath.Join(t.TempDir(), "clone")
		testGit(t, work, "clone", "-q", src, clone)
		testGit(t, clone, "remote", "set-url", "origin", filepath.Join(work, "no-such-origin"))
		var out bytes.Buffer
		output := filepath.Join(t.TempDir(), "output")
		gh := func(args ...string) ([]byte, error) {
			path := args[len(args)-1]
			if !strings.Contains(path, "/git/tags/") {
				return f.gh(args...)
			}
			id := testGit(t, clone, "rev-parse", "refs/tags/"+tag)
			if path != "repos/k0rdent/test/git/tags/"+id {
				return nil, fmt.Errorf("unexpected tag query %s", path)
			}
			commit := testGit(t, clone, "rev-parse", "refs/tags/"+tag+"^{commit}")
			return verifiedTagResponse(id, tag, commit, true, "valid"), nil
		}
		code := validateTag(tagValidation{env: env{"GITHUB_REF": "refs/heads/main", "GITHUB_REPOSITORY": "k0rdent/test",
			"GITHUB_OUTPUT": output, "RELEASE_TAG": tag, "ALLOW_MAJOR": "0"}, gh: gh, dir: clone, out: cliout.New(&out)})
		if code == 0 {
			written, err := os.ReadFile(output)
			resolved := testGit(t, clone, "rev-parse", "--verify", "refs/tags/"+tag+"^{commit}")
			want := "tag=" + tag + "\ntag_commit=" + resolved + "\n"
			if err != nil || string(written) != want {
				t.Fatalf("%s passed with outputs %q, %v, want %q", tag, written, err, want)
			}
		}
		return code, out.String()
	}
	validate := func(f *fakeGitHub, tag string) (int, string) { t.Helper(); return validateFrom(origin, f, tag) }
	// Each case is a tag, why, what the refusal says ("" for accepted), and
	// what GitHub answers differently from reset.
	type edit func(*fakeGitHub)
	rules := func(r string) edit { return func(f *fakeGitHub) { f.rules = r } }
	reviews := func(r string) edit { return func(f *fakeGitHub) { f.reviews["7"] = r } }
	reviewerRole := func(permission, role string) edit {
		return func(f *fakeGitHub) {
			f.permissions["reviewer"] = fmt.Sprintf(`{"permission":%q,"role_name":%q}`, permission, role)
		}
	}
	permissionError := func(login, message string) edit {
		return func(f *fakeGitHub) { f.permissionErrors[login] = errors.New(message) }
	}
	merge := func(branch, approver, head string) edit {
		return func(f *fakeGitHub) { prMerge(f, branch, merged, approver, head) }
	}
	release := func(author string, draft bool) edit {
		return func(f *fakeGitHub) {
			f.releases = fmt.Sprintf(`[{"tag_name":"v1.0.0-rc.1","draft":%t,"author":{"login":%q}}]`, draft, author)
		}
	}
	down := func(f *fakeGitHub) { f.down = true }
	permissionsDown := func(f *fakeGitHub) { f.permissionsDown = true }
	const unreviewed, v1 = "nobody but its author approved", "raises the major version from 0 to 1"
	cases := []struct {
		tag, why, want string
		edit           edit
	}{
		{"v0.1.0", "a tag on main", "", nil},
		{"v0.9.9", "a tag that was never pushed", "isn't a tag in this repository", nil},
		{"v0.1", "a tag that isn't SemVer", "Invalid release tag", nil},
		{"v0.1.0+build", "build metadata", "Invalid release tag", nil},
		{"v0.1.1", "a pull request's merge on a protected release branch", "", nil},
		{"v0.1.1", "an approval from a reviewer with write permission", "", reviewerRole("write", "write")},
		{"v0.1.1", "an approval from a reviewer with only a maintain role name", "", reviewerRole("", "maintain")},
		{"v0.1.1", "an approval from a reviewer with only a triage role name", `reviewer "reviewer" has triage permission`, reviewerRole("", "triage")},
		{"v0.1.1", "an approval from a reviewer with read permission", `reviewer "reviewer" has read permission`, reviewerRole("read", "read")},
		{"v0.1.1", "an approver whose permission lookup returns 404", `Couldn't confirm approver "reviewer"'s approval of the head. GitHub returned 404 for the reviewer's repository permission. The reviewer account may have lost access to the repository, may have been deleted, or the token may not be able to read that information. A reviewer with write access must approve the head.`, permissionError("reviewer", "gh: HTTP 404")},
		{"v0.1.1", "an empty reviewer permission answer", `Couldn't read repository permission for reviewer "reviewer": reading GitHub's answer: unexpected end of JSON input`,
			func(f *fakeGitHub) { f.emptyPermissionBodies["reviewer"] = true }},
		{"v0.1.1", "an approval whose reviewer permission can't be read", `Couldn't read repository permission for reviewer "reviewer": gh: HTTP 403`, permissionsDown},
		{"v0.1.1", "a write approver beside another approver whose permission lookup fails", "",
			func(f *fakeGitHub) {
				f.reviews["7"] = `[{"state":"APPROVED","user":{"login":"reviewer"},"commit_id":"h2"},{"state":"APPROVED","user":{"login":"other"},"commit_id":"h2"}]`
				f.permissionErrors["other"] = errors.New("gh: HTTP 403")
			}},
		{"v0.1.2", "a commit pushed straight to the release branch", "is not the merge of a pull request", nil},
		{"v0.2.0", "a v0.2 tag on release-v0.1.x", "neither origin/main nor origin/release-v0.2.x", nil},
		{"v0.3.1", "unreviewed release history outside main's own history", "is not the merge of a pull request", nil},
		{"v0.1.1", "a pull request rule with no approval", "without an approval",
			rules(strings.Replace(fullRules, `"required_approving_review_count":1`, `"required_approving_review_count":0`, 1))},
		{"v0.1.1", "required checks without CI", "doesn't require the CI check", rules(strings.Replace(fullRules, `{"context":"CI"}`, `{"context":"lint"}`, 1))},
		{"v0.1.1", "an empty rules answer", "has no pull_request rule", rules("[]")},
		{"v0.1.1", "a merge whose pull request went to another branch", "is not the merge of a pull request", merge("main", "reviewer", "h2")},
		{"v0.1.1", "a pull request nobody approved", unreviewed, reviews(`[{"state":"COMMENTED","user":{"login":"reviewer"}}]`)},
		{"v0.1.1", "a pull request only its author approved", unreviewed, merge("release-v0.1.x", "author", "h2")},
		{"v0.1.1", "an approval of an earlier head than the one that merged", unreviewed, merge("release-v0.1.x", "reviewer", "h1")},
		{"v0.1.1", "an approval its reviewer followed with changes requested", unreviewed,
			reviews(`[{"state":"APPROVED","user":{"login":"reviewer"},"commit_id":"h2"},{"state":"CHANGES_REQUESTED","user":{"login":"reviewer"},"commit_id":"h2"}]`)},
		{"v0.1.1", "an approval after changes requested, beside another reviewer's changes requested", "",
			reviews(`[{"state":"CHANGES_REQUESTED","user":{"login":"reviewer"},"commit_id":"h2"},{"state":"APPROVED","user":{"login":"reviewer"},"commit_id":"h2"},{"state":"CHANGES_REQUESTED","user":{"login":"other"},"commit_id":"h2"}]`)},
		{"v0.1.1", "GitHub's API failing", "HTTP 502", down},
		{"v0.4.0", "a tag on an intermediate commit of a fast-forward backport", "is not the merge of a pull request", nil},
		{"v0.4.1", "a tag on the approved head of a fast-forward backport", "", nil},
		{"v0.4.2", "a commit pushed straight to the branch after a fast-forward backport", "is not the merge of a pull request", nil},
		{"v0.4.1", "a fast-forwarded commit its pull request doesn't hold", "is not the merge of a pull request",
			func(f *fakeGitHub) { prFastForward(f, pick2, "reviewer", pick2, true, pick2) }},
		{"v0.4.1", "a fast-forward backport approved at its first commit only", unreviewed,
			func(f *fakeGitHub) { prFastForward(f, pick2, "reviewer", pick1, true, pick1, pick2) }},
		{"v0.4.1", "a fast-forward backport only its author approved", unreviewed,
			func(f *fakeGitHub) { prFastForward(f, pick2, "author", pick2, true, pick1, pick2) }},
		{"v0.4.1", "a backport pull request that never merged", "is not the merge of a pull request",
			func(f *fakeGitHub) { prFastForward(f, pick2, "reviewer", pick2, false, pick1, pick2) }},
		// The pull request's head isn't what landed: GitHub says it merged,
		// but its head is a commit the branch doesn't hold.
		{"v0.4.1", "a pull request whose head isn't on the branch", "is not the merge of a pull request",
			func(f *fakeGitHub) { prFastForward(f, feature, "reviewer", feature, true, pick1, pick2) }},
		{"v0.4.1", "an approved head that never reached the branch", "is not the merge of a pull request",
			func(f *fakeGitHub) { prFastForward(f, unlanded, "reviewer", unlanded, true, pick1, pick2, unlanded) }},
		// GitHub naming a commit its pull request's head doesn't hold isn't
		// enough: git has to agree.
		{"v0.4.2", "a commit after the pull request's head that GitHub lists in it", "is not the merge of a pull request",
			func(f *fakeGitHub) {
				prFastForward(f, pick2, "reviewer", pick2, true, pick1, pick2, straight)
				f.pulls[straight] = f.pulls[pick2]
			}},
		{"v0.4.1", "GitHub's pull request commits API failing", "HTTP 502",
			func(f *fakeGitHub) { f.commitsDown = true }},
		// The major gate counts only releases this workflow published. The
		// mistyped v1.0.0-rc.1 is a tag on main and nothing more, so v1.0.0
		// still needs the decision.
		{"v1.0.0", "a v1 tag that was never released", v1, nil},
		{"v1.0.0", "a v1 that only got as far as a draft", v1, release("github-actions[bot]", true)},
		{"v1.0.0", "a v1 release made by hand", v1, release("someone", false)},
		{"v1.0.0", "v1.0.0-rc.1 published by the workflow", "", release("github-actions[bot]", false)},
		{"v0.1.0", "GitHub's releases API failing", "HTTP 502", down},
	}
	for _, rule := range []string{"pull_request", "required_signatures", "required_status_checks", "non_fast_forward", "deletion"} {
		cases = append(cases, struct {
			tag, why, want string
			edit           edit
		}{"v0.1.1", "a release branch without " + rule, "has no " + rule + " rule", rules(withoutRule(t, rule))})
	}
	for _, c := range cases {
		f := reset()
		if c.edit != nil {
			c.edit(f)
		}
		code, out := validate(f, c.tag)
		checkTagValidationResult(t, c.tag, c.why, c.want, code, out)
	}

	f := reset()
	code, out := validate(f, "v0.4.1")
	checkTagValidationResult(t, "v0.4.1", "an approved fast-forward head and its lower commit", "", code, out)
	if got := f.permissionCalls["reviewer"]; got != 1 {
		t.Errorf("reviewer permission lookups = %d, want one per validation run", got)
	}

	// A writer can push a tag with any name, and the workflow's checkout
	// fetches every tag. A tag named after a remote branch must not stand in
	// for that branch. Each shadow case runs once without the tag, to show
	// the commit is refused on its own, and once with it.
	shadow := func(name string) (string, func(...string) string) {
		mirror := filepath.Join(work, name)
		testGit(t, work, "clone", "-q", "--mirror", origin, mirror)
		return mirror, func(args ...string) string { t.Helper(); return testGit(t, mirror, args...) }
	}
	const notOnBranch = "which is on the own history of neither origin/main nor origin/"
	mainShadow, m := shadow("main-shadow")
	rogue := m("commit-tree", "-p", "main", "-m", "never merged", "main^{tree}")
	m("branch", "rogue", rogue)
	m("tag", "v0.9.0", rogue)
	code, out = validateFrom(mainShadow, reset(), "v0.9.0")
	checkTagValidationResult(t, "v0.9.0", "an unmerged commit", notOnBranch+"release-v0.9.x", code, out)
	m("tag", "origin/main", rogue)
	code, out = validateFrom(mainShadow, reset(), "v0.9.0")
	checkTagValidationResult(t, "v0.9.0", "an unmerged commit under a tag named origin/main", notOnBranch+"release-v0.9.x", code, out)
	m("tag", "-d", "origin/main")
	m("tag", "refs/remotes/origin/main", rogue)
	code, out = validateFrom(mainShadow, reset(), "v0.9.0")
	checkTagValidationResult(t, "v0.9.0", "a tag named refs/remotes/origin/main",
		"::error title=Ambiguous git ref::git rev-list --first-parent refs/remotes/origin/main: git found more than one ref by that name. Delete the tag or branch that shares the name, then dispatch again.", code, out)
	// There's no release-v0.9.x branch, so nothing makes a tag named like its
	// full remote ref ambiguous. It still must not stand in for the branch.
	m("tag", "-d", "refs/remotes/origin/main")
	m("tag", "refs/remotes/origin/release-v0.9.x", rogue)
	code, out = validateFrom(mainShadow, reset(), "v0.9.0")
	checkTagValidationResult(t, "v0.9.0", "a tag named refs/remotes/origin/release-v0.9.x", notOnBranch+"release-v0.9.x", code, out)
	m("tag", "-d", "refs/remotes/origin/release-v0.9.x")

	// A reviewed merge follows an unreviewed commit on the release branch.
	// A tag named origin/main pointing to that commit cannot make it main history.
	const releaseBranch = "release-v0.9.x"
	side := m("commit-tree", "-p", rogue, "-m", "reviewed change", "main^{tree}")
	reviewedMerge := m("commit-tree", "-p", rogue, "-p", side, "-m", "reviewed merge", "main^{tree}")
	m("branch", releaseBranch, reviewedMerge)
	m("tag", "v0.9.1", reviewedMerge)
	withReviewedMerge := func() *fakeGitHub {
		f := reset()
		prMerge(f, releaseBranch, reviewedMerge, "reviewer", "h2")
		return f
	}
	wantUnreviewed := "::error title=" + unreviewedCommitTitle + "::" + rogue + " on " + releaseBranch
	code, out = validateFrom(mainShadow, withReviewedMerge(), "v0.9.1")
	checkTagValidationResult(t, "v0.9.1", "an unreviewed commit before the reviewed merge", wantUnreviewed, code, out)
	m("tag", "origin/main", rogue)
	code, out = validateFrom(mainShadow, withReviewedMerge(), "v0.9.1")
	checkTagValidationResult(t, "v0.9.1", "an unreviewed commit under a tag named origin/main before the reviewed merge", wantUnreviewed, code, out)

	// GitHub says the backport's later head merged, but the branch never
	// received it.
	branchShadow, b := shadow("branch-shadow")
	b("tag", "v0.4.3", unlanded)
	landed := func() *fakeGitHub {
		f := reset()
		prFastForward(f, unlanded, "reviewer", unlanded, true, pick1, pick2, unlanded)
		f.pulls[unlanded] = f.pulls[pick2]
		return f
	}
	code, out = validateFrom(branchShadow, landed(), "v0.4.3")
	checkTagValidationResult(t, "v0.4.3", "a head the release branch never received", notOnBranch+"release-v0.4.x", code, out)
	b("tag", "origin/release-v0.4.x", unlanded)
	code, out = validateFrom(branchShadow, landed(), "v0.4.3")
	checkTagValidationResult(t, "v0.4.3", "a head under a tag named origin/release-v0.4.x", notOnBranch+"release-v0.4.x", code, out)
	// A tag named after the tagged commit's hash, pointing somewhere else.
	// git reads 40 hex digits as that commit before any ref, so the release
	// still validates against the commit itself.
	b("tag", pick2, unlanded)
	code, out = validateFrom(branchShadow, reset(), "v0.4.1")
	checkTagValidationResult(t, "v0.4.1", "a tag named after the tagged commit's hash", "", code, out)

	checkDispatchFromMain(t, reset().gh)
}

// The major gate refuses a tag that raises the major version past the latest
// published release, lets every other release through, and says what is
// open when it refuses. A gate that blocks every v1 patch only teaches
// people to tick the override.
func TestReleaseBranchHistoryAfterSync(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	origin := filepath.Join(work, "origin")
	testGit(t, work, "init", "-q", "-b", "main", origin)
	g := func(args ...string) string { t.Helper(); return testGit(t, origin, args...) }
	g("commit", "-q", "--allow-empty", "-m", "base")
	g("checkout", "-q", "-b", "release-v0.1.x")
	g("commit", "-q", "--allow-empty", "-m", "unreviewed release commit")
	tagged := g("rev-parse", "HEAD")
	g("tag", "-a", "-m", "release", "v0.1.1")
	g("checkout", "-q", "main")
	g("merge", "-q", "--no-ff", "-m", "sync main from release", "release-v0.1.x")
	g("checkout", "-q", "release-v0.1.x")
	g("merge", "-q", "--no-ff", "-m", "sync release from main", "main")

	clone := filepath.Join(work, "clone")
	testGit(t, work, "clone", "-q", origin, clone)
	const branch = "release-v0.1.x"
	validate := func(f *fakeGitHub) (int, string) {
		t.Helper()
		var out bytes.Buffer
		v := tagValidation{gh: f.gh, dir: clone, out: cliout.New(&out)}
		return v.validateReleaseBranch("k0rdent/test", "v0.1.1", tagged, branch), out.String()
	}
	unreviewed := &fakeGitHub{rules: fullRules, pulls: map[string]string{}, reviews: map[string]string{}, commits: map[string]string{}}
	if code, out := validate(unreviewed); code == 0 || !strings.Contains(out, "unreviewed commit") {
		t.Fatalf("an unreviewed tagged commit was accepted after the branch sync: exit %d, output %q", code, out)
	}
	if !slices.Contains(unreviewed.pullCalls, tagged) {
		t.Fatalf("the review API was not called for tagged commit %s: %v", tagged, unreviewed.pullCalls)
	}

	reviewed := &fakeGitHub{rules: fullRules, pulls: map[string]string{
		tagged: fmt.Sprintf(`[{"number":7,"user":{"login":"author"},"merged_at":"2026-01-01T00:00:00Z","base":{"ref":%q},"merge_commit_sha":%q,"head":{"sha":"h2"}}]`, branch, tagged),
	}, reviews: map[string]string{"7": `[{"state":"APPROVED","user":{"login":"reviewer"},"commit_id":"h2"}]`}, commits: map[string]string{},
		permissions: map[string]string{"reviewer": `{"permission":"write"}`}}
	if code, out := validate(reviewed); code != 0 {
		t.Fatalf("the reviewed tagged commit was refused after the branch sync: exit %d, output %q", code, out)
	}
}

func TestReviewReviewedTagAfterMainSync(t *testing.T) {
	work := t.TempDir()
	origin := filepath.Join(work, "origin")
	testGit(t, work, "init", "-q", "-b", "main", origin)
	g := func(args ...string) string { t.Helper(); return testGit(t, origin, args...) }
	g("commit", "-q", "--allow-empty", "-m", "base")
	g("checkout", "-q", "-b", "release-v0.1.x")
	g("commit", "-q", "--allow-empty", "-m", "reviewed release merge")
	tagged := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")
	g("merge", "-q", "--no-ff", "-m", "one-way sync into main", "release-v0.1.x")
	g("tag", "-a", "-m", "release", "v0.1.1", tagged)

	clone := filepath.Join(work, "clone")
	testGit(t, work, "clone", "-q", origin, clone)
	const branch = "release-v0.1.x"
	f := &fakeGitHub{rules: fullRules, pulls: map[string]string{
		tagged: fmt.Sprintf(`[{"number":7,"user":{"login":"author"},"merged_at":"2026-01-01T00:00:00Z","base":{"ref":%q},"merge_commit_sha":%q,"head":{"sha":"h2"}}]`, branch, tagged),
	}, reviews: map[string]string{"7": `[{"state":"APPROVED","user":{"login":"reviewer"},"commit_id":"h2"}]`}, commits: map[string]string{},
		permissions: map[string]string{"reviewer": `{"permission":"write"}`}}
	var out bytes.Buffer
	v := tagValidation{gh: f.gh, dir: clone, out: cliout.New(&out)}
	if code := v.validateReleaseBranch("k0rdent/test", "v0.1.1", tagged, branch); code != 0 {
		t.Fatalf("reviewed tag after one-way main sync returned exit %d: %s", code, &out)
	}
}

func TestReviewedBackportAfterMainSync(t *testing.T) {
	work := t.TempDir()
	origin := filepath.Join(work, "origin")
	testGit(t, work, "init", "-q", "-b", "main", origin)
	g := func(args ...string) string { t.Helper(); return testGit(t, origin, args...) }
	g("commit", "-q", "--allow-empty", "-m", "base")
	g("checkout", "-q", "-b", "release-v0.1.x")
	g("commit", "-q", "--allow-empty", "-m", "first release fix")
	first := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")
	g("merge", "-q", "--no-ff", "-m", "one-way sync into main", "release-v0.1.x")
	g("tag", "-a", "-m", "release", "v0.1.1")
	g("checkout", "-q", "release-v0.1.x")
	g("commit", "-q", "--allow-empty", "-m", "reviewed backport")
	tagged := g("rev-parse", "HEAD")
	g("tag", "-a", "-m", "release", "v0.1.2")

	clone := filepath.Join(work, "clone")
	testGit(t, work, "clone", "-q", origin, clone)
	const branch = "release-v0.1.x"
	f := &fakeGitHub{rules: fullRules, pulls: map[string]string{
		tagged: fmt.Sprintf(`[{"number":7,"user":{"login":"author"},"merged_at":"2026-01-01T00:00:00Z","base":{"ref":%q},"merge_commit_sha":%q,"head":{"sha":"h2"}}]`, branch, tagged),
	}, reviews: map[string]string{"7": `[{"state":"APPROVED","user":{"login":"reviewer"},"commit_id":"h2"}]`}, commits: map[string]string{},
		permissions: map[string]string{"reviewer": `{"permission":"write"}`}}
	f.pulls[first] = fmt.Sprintf(`[{"number":7,"user":{"login":"author"},"merged_at":"2026-01-01T00:00:00Z","base":{"ref":%q},"merge_commit_sha":%q,"head":{"sha":"h2"}}]`, branch, first)
	var out bytes.Buffer
	v := tagValidation{gh: f.gh, dir: clone, out: cliout.New(&out)}
	if code := v.validateReleaseBranch("k0rdent/test", "v0.1.2", tagged, branch); code != 0 {
		t.Fatalf("reviewed backport after one-way main sync returned exit %d: %s", code, &out)
	}
}

func TestReleaseBranchWithoutMainIntersection(t *testing.T) {
	work := t.TempDir()
	origin := filepath.Join(work, "origin")
	testGit(t, work, "init", "-q", "-b", "main", origin)
	g := func(args ...string) string { t.Helper(); return testGit(t, origin, args...) }
	g("commit", "-q", "--allow-empty", "-m", "main root")
	g("checkout", "-q", "--orphan", "release-v0.1.x")
	g("commit", "-q", "--allow-empty", "-m", "unrelated release root")
	tagged := g("rev-parse", "HEAD")

	clone := filepath.Join(work, "clone")
	testGit(t, work, "clone", "-q", origin, clone)
	f := &fakeGitHub{rules: fullRules, pulls: map[string]string{}, reviews: map[string]string{}, commits: map[string]string{}}
	var out bytes.Buffer
	v := tagValidation{gh: f.gh, dir: clone, out: cliout.New(&out)}
	code := v.validateReleaseBranch("k0rdent/test", "v0.1.1", tagged, "release-v0.1.x")
	if code == 0 || !strings.Contains(out.String(), "Release branch doesn't start from main") {
		t.Fatalf("disjoint release history returned exit %d: %s", code, &out)
	}
}

func TestMajorReleaseGate(t *testing.T) {
	t.Parallel()
	gate := func(allow bool, tag string, published ...string) (bool, string) {
		var out bytes.Buffer
		ok := majorGate(tag, published, allow, cliout.New(&out), cliout.New(&out))
		return ok, out.String()
	}
	v0 := []string{"v0.1.0", "v0.2.0-rc.1", "v0.2.0"}
	v1 := append(slices.Clone(v0), "v1.0.0")
	with := func(list []string, more ...string) []string { return append(slices.Clone(list), more...) }
	for _, c := range []struct {
		why       string
		tags      []string
		published []string
		allow, ok bool
	}{
		// Nothing published yet: 0.x is free, v1 is a decision. The dispatch
		// passes one empty entry when there is no release at all.
		{"no release yet", []string{"v0.1.0"}, nil, false, true},
		{"no release yet, one empty entry", []string{"v0.1.0"}, []string{""}, false, true},
		{"v0 to v1 with no release", []string{"v1.0.0"}, nil, false, false},
		{"v0 to v1 with no release, one empty entry", []string{"v1.0.0"}, []string{""}, false, false},
		{"0.x after 0.x", []string{"v0.2.1", "v0.3.0", "v0.12.3", "v0.3.0-rc1", "v0.3.0-beta.1"}, v0, false, true},
		{"past the latest major, 0", []string{"v1.0.0", "v1.0.0-rc.1", "v2.0.0"}, v0, false, false},
		// A tag can't be its own precedent, even if it shows up in the list.
		{"v1.0.0 is its own only v1", []string{"v1.0.0"}, with(v0, "v1.0.0"), false, false},
		// Only well-formed versions count, so junk in the list opens nothing.
		{"junk in the list", []string{"v1.0.0"}, with(v0, "v1", "v1.0", "v01.0.0", "v1.0.0+build", "v1.0.0 ", "not-a-tag"), false, false},
		{"the override", []string{"v1.0.0"}, v0, true, true},
		// A published candidate opens its major: the override was ticked for
		// it.
		{"v1.0.0-rc.1 is published", []string{"v1.0.0"}, with(v0, "v1.0.0-rc.1"), false, true},
		// Once v1 is published, v1 releases are routine.
		{"v1 is published", []string{"v1.0.1", "v1.2.3", "v1.3.0-rc.1", "v0.2.2"}, v1, false, true},
		{"v2 after v1", []string{"v2.0.0", "v2.0.0-rc.1"}, v1, false, false},
		// Order doesn't matter: the highest published major wins.
		{"v3 published before older ones", []string{"v3.0.1"}, []string{"v3.0.0", "v1.0.0", "v0.1.0"}, false, true},
		// Malformed tags are refused even with the override.
		{"malformed", []string{"not-a-tag", "v1.2", "v1.2.3+build.1", "v1.2.3-rc.1+build", "v01.2.3", "v1.02.3", "v1.2.03", "v1.2.3-01", "v1.2.3;id"}, nil, true, false},
	} {
		for _, tag := range c.tags {
			if ok, out := gate(c.allow, tag, c.published...); ok != c.ok {
				t.Errorf("%s: %s allowed %v, want %v\n%s", c.why, tag, ok, c.ok, out)
			}
		}
	}
	// A refusal says what is open, and how to clear it.
	for tag, needles := range map[string][]string{"v1.0.0": {"allow_major", "history", "0.x"}, "v2.0.0": {"allow_major", "BREAKING CHANGES"}} {
		published := map[string][]string{"v1.0.0": v0, "v2.0.0": v1}[tag]
		_, out := gate(false, tag, published...)
		for _, needle := range needles {
			if !strings.Contains(out, needle) || strings.Contains(out, "ALLOW_MAJOR") {
				t.Errorf("the %s refusal doesn't mention %s, or names internal plumbing\n%s", tag, needle, out)
			}
		}
	}

	// The gate runs only inside tag, which reads the dispatch's ALLOW_MAJOR.
	// A subcommand of its own had no caller and read a different variable.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"major", "v1.0.0", "v0.1.0"}, env{"RELEASE_ALLOW_MAJOR": "1"}, &stdout, &stderr); code != 2 {
		t.Errorf("release major exited %d, want 2 for no such subcommand\n%s", code, stderr.String())
	}
}

func seedTagValidationHistory(t *testing.T, origin string) {
	t.Helper()
	// A long history, so rev-list prints more than a pipe holds. A check
	// that stops reading at the first match would see only part of it.
	var history bytes.Buffer
	for i := 1; i <= 2001; i++ {
		fmt.Fprintf(&history, "commit refs/heads/main\nmark :%d\ncommitter t <t@example.invalid> %d +0000\n", i, 1700000000+i)
		msg := fmt.Sprintf("history %d", i)
		fmt.Fprintf(&history, "data %d\n%s\n", len(msg), msg)
		if i > 1 {
			fmt.Fprintf(&history, "from :%d\n", i-1)
		}
		history.WriteString("\n")
	}
	imp := exec.Command("git", "fast-import", "--quiet")
	imp.Dir, imp.Stdin = origin, &history
	imp.Env = testutil.GitEnv()
	if out, err := imp.CombinedOutput(); err != nil {
		t.Fatalf("fast-import: %v\n%s", err, out)
	}
}

func checkTagValidationResult(t *testing.T, tag, why, want string, code int, out string) {
	t.Helper()
	switch {
	case want == "" && code != 0:
		t.Errorf("%s was refused (%s)\n%s", tag, why, out)
	case want != "" && code == 0:
		t.Errorf("%s was accepted (%s)", tag, why)
	case !strings.Contains(out, want):
		t.Errorf("%s was refused, but not for %s\n%s", tag, why, out)
	}
}

func checkDispatchFromMain(t *testing.T, runGH gh) {
	t.Helper()
	var out bytes.Buffer
	if code := validateTag(tagValidation{env: env{"GITHUB_REF": "refs/heads/release-v0.1.x", "RELEASE_TAG": "v0.1.0"}, gh: runGH, out: cliout.New(&out)}); code == 0 ||
		!strings.Contains(out.String(), "Dispatcher must run from main") {
		t.Errorf("a dispatch from another branch was accepted: %d\n%s", code, out.String())
	}
}
