package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

// Strict SemVer with an optional prerelease and no build metadata.
var semver = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
	`(-(0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

// branchRule is one rule of a branch's ruleset, as GitHub's API returns it.
type branchRule struct {
	Type       string `json:"type"`
	Parameters struct {
		Approvals *int `json:"required_approving_review_count"`
		Checks    []struct {
			Context string `json:"context"`
		} `json:"required_status_checks"`
	} `json:"parameters"`
}

// pullRequest is a pull request a commit belongs to.
type pullRequest struct {
	Number   int     `json:"number"`
	MergedAt *string `json:"merged_at"`
	MergeSHA string  `json:"merge_commit_sha"`
	User     struct {
		Login string `json:"login"`
	} `json:"user"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// tagValidation is release-dispatch.yml's validate step: it reads RELEASE_TAG,
// ALLOW_MAJOR, GITHUB_REF, GITHUB_REPOSITORY and GITHUB_OUTPUT from env, runs
// git in dir, the checkout of main, and asks GitHub through gh.
type tagValidation struct {
	env env
	gh  gh
	dir string
	out *cliout.Writer
}

// refuse prints a workflow error and returns the step's failing exit code.
func (v tagValidation) refuse(title, format string, args ...any) int {
	v.out.Printf("::error title=%s::%s\n", title, fmt.Sprintf(format, args...))
	return 1
}

func (v tagValidation) git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = v.dir
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// onOwnHistory is whether commit is on ref's own history, its first parents.
// main takes squash merges, and a release branch takes squash merges and
// backports pushed by fast-forward, so today that's every commit either
// holds. A merge commit, which older history has, makes every commit of the
// merged branch reachable, including one a later commit on that branch undid
// before review saw the result, and only its first parents count.
func (v tagValidation) onOwnHistory(commit, ref string) bool {
	history, err := v.git("rev-list", "--first-parent", ref)
	return err == nil && slices.Contains(strings.Split(history, "\n"), commit)
}

// api is the JSON of a gh api call under repos/repo/, every page of it when
// paginate is set: gh prints each page as its own value.
func (v tagValidation) api(repo, path string, paginate bool, into any) error {
	path = "repos/" + repo + "/" + path
	args := []string{"api", path}
	if paginate {
		args = []string{"api", "--paginate", path}
	}
	out, err := v.gh(args...)
	if err != nil {
		return err
	}
	return decodePages(out, into)
}

// decodePages decodes one JSON array, or several back to back, into the
// slice into points at.
func decodePages(out []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(out))
	var all []json.RawMessage
	for {
		var page []json.RawMessage
		err := dec.Decode(&page)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading GitHub's answer: %w", err)
		}
		all = append(all, page...)
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// mainRef is main as fetched from GitHub.
const mainRef = "origin/main"

func validateTag(v tagValidation) int {
	if v.env["GITHUB_REF"] != "refs/heads/main" {
		return v.refuse("Dispatcher must run from main", "Start this workflow from the default branch.")
	}
	tag := v.env["RELEASE_TAG"]
	m := semver.FindStringSubmatch(tag)
	if m == nil {
		return v.refuse("Invalid release tag", "Expected vMAJOR.MINOR.PATCH, optionally followed by a SemVer prerelease. Build metadata is not accepted.")
	}
	tagCommit, err := v.git("rev-parse", "--verify", "--quiet", "refs/tags/"+tag+"^{commit}")
	if err != nil || tagCommit == "" {
		return v.refuse("Release tag not found", "%s isn't a tag in this repository. Push the tag before dispatching.", tag)
	}
	repo := v.env["GITHUB_REPOSITORY"]

	// A tag is built from main's own history, or from its own minor's release
	// branch: v0.1.0-rc.2 and v0.1.1 from release-v0.1.x. Release branches
	// never merge back into main, so a tag that is reachable from main but
	// not on its own history takes the release-branch path below and has to
	// pass it.
	if !v.onOwnHistory(tagCommit, mainRef) {
		if code := v.validateReleaseBranch(repo, tag, tagCommit, fmt.Sprintf("release-v%s.%s.x", m[1], m[2])); code != 0 {
			return code
		}
	}

	// A major version is a decision, not a step. A major counts as released
	// only once this workflow has published it: not a draft, and made by
	// this workflow's token rather than by hand. A tag alone doesn't count,
	// since a mistaken one can never be deleted.
	var releases []struct {
		Tag    string `json:"tag_name"`
		Draft  bool   `json:"draft"`
		Author struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	if err = v.api(repo, "releases?per_page=100", true, &releases); err != nil {
		v.out.Println(err)
		return 1
	}
	var published []string
	for _, r := range releases {
		if !r.Draft && r.Author.Login == "github-actions[bot]" {
			published = append(published, r.Tag)
		}
	}
	if !majorGate(tag, published, v.env["ALLOW_MAJOR"] == "1", v.out, v.out) {
		return 1
	}

	f, err := os.OpenFile(v.env["GITHUB_OUTPUT"], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		v.out.Println("GITHUB_OUTPUT:", err)
		return 1
	}
	_, err = fmt.Fprintf(f, "tag=%s\ntag_commit=%s\n", tag, tagCommit)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		v.out.Println("GITHUB_OUTPUT:", err)
		return 1
	}
	return 0
}

// reviewed requires commit to have landed on branch through a pull request
// into it, approved by someone other than its author at the head that
// merged. The commit is either the pull request's merge, which a squash
// merge makes, or one of its commits when its head was pushed to the branch
// by fast-forward, which is how a backport of several cherry-picks lands.
// The approval has to be of that head: GitHub keeps an approval through later
// pushes unless stale reviews are dismissed, so an approval of an earlier head
// proves nothing about what merged. The rule may have been added, or
// validateReleaseBranch checks a tag that isn't on main's own history is on
// its own minor's release branch, which GitHub protects like main and whose
// every commit landed through an approved pull request.
func (v tagValidation) validateReleaseBranch(repo, tag, tagCommit, branch string) int {
	remote := "origin/" + branch
	if _, rerr := v.git("rev-parse", "--verify", "--quiet", "refs/remotes/"+remote); rerr != nil || !v.onOwnHistory(tagCommit, remote) {
		return v.refuse("Release tag is not a commit of a release branch",
			"%s resolves to %s, which is on the own history of neither origin/main nor origin/%s. Tag a commit made on one of them, such as a pull request's merge.",
			tag, tagCommit, branch)
	}

	// The branch's rules, as GitHub enforces them now. Every one main
	// has, plus no deletion. A failed or empty answer stops here.
	var rules []branchRule
	if err := v.api(repo, "rules/branches/"+branch, false, &rules); err != nil {
		v.out.Println(err)
		return 1
	}
	if gap := protectionGap(rules); gap != "" {
		return v.refuse("Release branch is not protected", "%s %s", branch, gap)
	}

	// Rules say what GitHub refuses from now on, not how the branch got
	// its commits. A pull_request rule doesn't stop the push that creates
	// a branch, so a branch could start with commits nobody reviewed. The
	// branch has to start from main's own history, and every commit on its
	// own history since then has to have landed through an approved pull
	// request into it.
	branchPoint, err := v.git("merge-base", mainRef, remote)
	if err != nil || !v.onOwnHistory(branchPoint, mainRef) {
		return v.refuse("Release branch doesn't start from main", "%s leaves main at %s, which is not a commit of main's own history.", branch, branchPoint)
	}
	commits, err := v.git("rev-list", "--first-parent", tagCommit, "^"+branchPoint)
	if err != nil {
		v.out.Println("git rev-list:", err)
		return 1
	}
	for _, commit := range strings.Fields(commits) {
		if code := v.reviewed(repo, branch, commit); code != 0 {
			return code
		}
	}
	return 0
}

// protectionGap says what a release branch's rules lack, finishing a sentence
// that starts with the branch's name, or is "" when nothing.
func protectionGap(rules []branchRule) string {
	for _, want := range []string{"pull_request", "required_signatures", "required_status_checks", "non_fast_forward", "deletion"} {
		if !slices.ContainsFunc(rules, func(r branchRule) bool {
			return r.Type == want
		}) {
			return "has no " + want + " rule. Protect it like main before releasing from it."
		}
	}
	approvals, ci := 0, false
	for _, r := range rules {
		if r.Type == "pull_request" && r.Parameters.Approvals != nil {
			approvals = max(approvals, *r.Parameters.Approvals)
		}
		if r.Type == "required_status_checks" {
			for _, c := range r.Parameters.Checks {
				ci = ci || c.Context == "CI"
			}
		}
	}
	if approvals < 1 {
		return "lets a pull request merge without an approval."
	}
	if !ci {
		return "doesn't require the CI check."
	}
	return ""
}

// loosened, after the pull request merged, so this asks anyway.
func (v tagValidation) reviewed(repo, branch, commit string) int {
	var pulls []pullRequest
	if err := v.api(repo, "commits/"+commit+"/pulls", false, &pulls); err != nil {
		v.out.Println(err)
		return 1
	}
	i := slices.IndexFunc(pulls, func(p pullRequest) bool {
		return p.MergedAt != nil && p.Base.Ref == branch && p.MergeSHA == commit
	})
	if i < 0 {
		var err error
		if i, err = v.fastForwarded(repo, branch, commit, pulls); err != nil {
			v.out.Println(err)
			return 1
		}
	}
	if i < 0 {
		return v.refuse("Release branch has an unreviewed commit",
			"%s on %s is not the merge of a pull request into it, or a commit of a merged pull request whose head is on it. "+
				"Release from a branch that only takes pull requests.", commit, branch)
	}
	pull := pulls[i]

	var reviews []struct {
		State    string `json:"state"`
		CommitID string `json:"commit_id"`
		User     struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := v.api(repo, "pulls/"+strconv.Itoa(pull.Number)+"/reviews", true, &reviews); err != nil {
		v.out.Println(err)
		return 1
	}
	// Each reviewer's last word on the merged head counts, so an approval
	// they followed with changes requested doesn't.
	last := map[string]string{}
	for _, r := range reviews {
		if r.User.Login != pull.User.Login && r.CommitID == pull.Head.SHA && (r.State == "APPROVED" || r.State == "CHANGES_REQUESTED") {
			last[r.User.Login] = r.State
		}
	}
	for _, state := range last {
		if state == "APPROVED" {
			return 0
		}
	}
	return v.refuse("Release branch has an unreviewed commit",
		"%s on %s merged pull request #%d, whose merged head %s nobody but its author approved.", commit, branch, pull.Number, pull.Head.SHA)
}

// fastForwarded is the index in pulls of a pull request merged into branch
// whose head is on the branch's own history and holds commit, one of the
// pull request's own commits: its head landed by fast-forward. It's -1 when
// there is none.
func (v tagValidation) fastForwarded(repo, branch, commit string, pulls []pullRequest) (int, error) {
	for i, p := range pulls {
		if p.MergedAt == nil || p.Base.Ref != branch || p.Head.SHA == "" || !v.onOwnHistory(p.Head.SHA, "origin/"+branch) {
			continue
		}
		if _, err := v.git("merge-base", "--is-ancestor", commit, p.Head.SHA); err != nil {
			continue
		}
		var commits []struct {
			SHA string `json:"sha"`
		}
		if err := v.api(repo, "pulls/"+strconv.Itoa(p.Number)+"/commits", true, &commits); err != nil {
			return -1, err
		}
		for _, c := range commits {
			if c.SHA == commit {
				return i, nil
			}
		}
	}
	return -1, nil
}

// majorGate refuses a tag whose major version is higher than any published
// release, until somebody decides to make it.
//
// A new major is a compatibility claim to every user, and v1 is also the
// point at which the repository has to be public for the registry to serve
// it. Those are decisions, not steps. A release within an already released
// major is routine and passes. The release dispatch's allow_major input
// clears it.
//
// Only a release the release workflow published counts: a tag proves
// nothing, since pushing one starts nothing and the tag ruleset keeps a
// mistaken one forever. Counted, a v1.0.0-rc.1 pushed by mistake would wave
// every later v1 through, with nobody deciding anything.
func majorGate(tag string, published []string, allow bool, stdout, stderr *cliout.Writer) bool {
	m := semver.FindStringSubmatch(tag)
	if m == nil {
		stderr.Printf("check-major-release: %q is not vMAJOR.MINOR.PATCH with an optional prerelease\n", tag)
		return false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		stderr.Printf("check-major-release: %q has a major version too large to read\n", tag)
		return false
	}
	latest := 0
	for _, released := range published {
		if r := semver.FindStringSubmatch(released); released != tag && r != nil {
			if n, err := strconv.Atoi(r[1]); err == nil {
				latest = max(latest, n)
			}
		}
	}
	if major <= latest {
		return true
	}
	if allow {
		stdout.Printf("check-major-release: %s cleared by the allow_major input\n", tag)
		return true
	}
	stderr.Printf("::error title=Major version release is gated::%s raises the major version from %d to %d. It needs a decision, not a tag.\n", tag, latest, major)
	// Printed rather than linked, because the person holding the tag is the
	// person who needs the list.
	if latest == 0 {
		stderr.Print(`
Still open, and each one is harder to undo after the publish than before it:

  1. The upstream API is 0.x. A v1 provider claims a compatibility promise
     over an interface that has not made one. Staying 0.x is the segment
     norm, not a stigma.

  2. Going public exposes the history, not only the working tree.
     Deleting a file today does not remove it from the log. main is small
     and has been rewritten before, so this is minutes of work, but it
     has to happen before the repository is public and not after.

  3. The registry has no alias and no unpublish. This is the one
     irreversible step in the sequence.
`)
	} else {
		stderr.Print(`
A new major tells every user their configuration may break. Before it ships,
CHANGELOG.md needs this version's BREAKING CHANGES section, rendered from the
breaking-change entries in .changelog/, and docs/public-compatibility.md the
migration for each line in it. The registry has no unpublish.
`)
	}
	stderr.Print(`
When that is settled, re-run the Dispatch signed provider release workflow
with the allow_major input ticked.
`)
	return false
}
