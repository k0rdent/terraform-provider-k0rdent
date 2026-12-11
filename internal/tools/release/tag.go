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

var semver = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
	`(-(0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

type branchRule struct {
	Type       string `json:"type"`
	Parameters struct {
		Approvals *int                `json:"required_approving_review_count"`
		Checks    []branchStatusCheck `json:"required_status_checks"`
	} `json:"parameters"`
}

type branchStatusCheck = struct {
	Context string `json:"context"`
}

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

type pullReview struct {
	State    string `json:"state"`
	CommitID string `json:"commit_id"`
	User     struct {
		Login string `json:"login"`
	} `json:"user"`
}

type repositoryPermission struct {
	role string
	err  error
}

var errReviewerNoAccess = errors.New("approver has no repository access")

const unreviewedCommitTitle = "Release branch has an unreviewed commit"

type tagValidation struct {
	env                 env
	gh                  gh
	dir                 string
	out                 *cliout.Writer
	reviewerPermissions map[string]repositoryPermission
}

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

func (v tagValidation) onOwnHistory(commit, ref string) bool {
	history, err := v.git("rev-list", "--first-parent", ref)
	return err == nil && slices.Contains(strings.Split(history, "\n"), commit)
}

// With pagination, gh prints a separate JSON value for each repos/repo/ result page.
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
	if paginate {
		return decodePages(out, into)
	}
	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("reading GitHub's answer: %w", err)
	}
	return nil
}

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

const mainRef = "origin/main"

func validateTag(v tagValidation) int {
	v.reviewerPermissions = map[string]repositoryPermission{}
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

	if !v.onOwnHistory(tagCommit, mainRef) {
		if code := v.validateReleaseBranch(repo, tag, tagCommit, fmt.Sprintf("release-v%s.%s.x", m[1], m[2])); code != 0 {
			return code
		}
	}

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

func (v tagValidation) validateReleaseBranch(repo, tag, tagCommit, branch string) int {
	remote := "origin/" + branch
	if _, rerr := v.git("rev-parse", "--verify", "--quiet", "refs/remotes/"+remote); rerr != nil || !v.onOwnHistory(tagCommit, remote) {
		return v.refuse("Release tag is not a commit of a release branch",
			"%s resolves to %s, which is on the own history of neither origin/main nor origin/%s. Tag a commit made on one of them, such as a pull request's merge.",
			tag, tagCommit, branch)
	}

	var rules []branchRule
	if err := v.api(repo, "rules/branches/"+branch, false, &rules); err != nil {
		v.out.Println(err)
		return 1
	}
	if gap := protectionGap(rules); gap != "" {
		return v.refuse("Release branch is not protected", "%s %s", branch, gap)
	}

	branchPoint, err := v.git("merge-base", mainRef, remote)
	if err != nil || !v.onOwnHistory(branchPoint, mainRef) {
		return v.refuse("Release branch doesn't start from main", "%s leaves main at %s, which is not a commit of main's own history.", branch, branchPoint)
	}
	commits, err := v.git("rev-list", "--first-parent", tagCommit, "^"+branchPoint)
	if err != nil {
		v.out.Println("git rev-list:", err)
		return 1
	}
	for i, commit := range strings.Fields(commits) {
		if code := v.reviewed(repo, branch, commit, i == 0); code != 0 {
			return code
		}
	}
	return 0
}

func protectionGap(rules []branchRule) string {
	for _, kind := range []string{"pull_request", "required_signatures", "required_status_checks", "non_fast_forward", "deletion"} {
		if !slices.ContainsFunc(rules, func(r branchRule) bool { return r.Type == kind }) {
			return "has no " + kind + " rule. Protect it like main before releasing from it."
		}
	}
	if !slices.ContainsFunc(rules, func(r branchRule) bool {
		return r.Type == "pull_request" && r.Parameters.Approvals != nil && *r.Parameters.Approvals > 0
	}) {
		return "lets a pull request merge without an approval."
	}
	if !slices.ContainsFunc(rules, func(r branchRule) bool {
		return r.Type == "required_status_checks" && slices.ContainsFunc(r.Parameters.Checks, func(check branchStatusCheck) bool { return check.Context == "CI" })
	}) {
		return "doesn't require the CI check."
	}
	return ""
}

func (v tagValidation) reviewed(repo, branch, commit string, tagged bool) int {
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
		if i, err = v.fastForwarded(repo, branch, commit, pulls, tagged); err != nil {
			v.out.Println(err)
			return 1
		}
	}
	if i < 0 {
		return v.refuse(unreviewedCommitTitle,
			"%s on %s is not the merge of a pull request into it, or a commit of a merged pull request whose head is on it. "+
				"Release from a branch that only takes pull requests.", commit, branch)
	}
	pull := pulls[i]

	var reviews []pullReview
	if err := v.api(repo, "pulls/"+strconv.Itoa(pull.Number)+"/reviews", true, &reviews); err != nil {
		v.out.Println(err)
		return 1
	}
	return v.reviewedApproval(repo, branch, commit, pull, approvedReviewers(pull, reviews))
}

func approvedReviewers(pull pullRequest, reviews []pullReview) []string {
	last := map[string]string{}
	for _, r := range reviews {
		if r.User.Login != pull.User.Login && r.CommitID == pull.Head.SHA && (r.State == "APPROVED" || r.State == "CHANGES_REQUESTED") {
			last[r.User.Login] = r.State
		}
	}
	var approved []string
	for login, state := range last {
		if state == "APPROVED" {
			approved = append(approved, login)
		}
	}
	slices.Sort(approved)
	return approved
}

func (v tagValidation) reviewedApproval(repo, branch, commit string, pull pullRequest, approved []string) int {
	var insufficient []string
	var failedLogin string
	var permissionErr error
	for _, login := range approved {
		role, err := v.reviewerRole(repo, login)
		if err != nil {
			if permissionErr == nil {
				failedLogin, permissionErr = login, err
			}
			continue
		}
		if role == "write" || role == "maintain" || role == "admin" {
			return 0
		}
		insufficient = append(insufficient, fmt.Sprintf("reviewer %q has %s permission", login, role))
	}
	if permissionErr != nil {
		return v.refuseReviewerPermission(failedLogin, permissionErr)
	}
	if len(insufficient) > 0 {
		return v.refuse(unreviewedCommitTitle,
			"%s on %s merged pull request #%d, whose merged head %s has no approval from a reviewer with write, "+
				"maintain or admin permission. %s.", commit, branch, pull.Number, pull.Head.SHA, strings.Join(insufficient, ", "))
	}
	return v.refuse(unreviewedCommitTitle,
		"%s on %s merged pull request #%d, whose merged head %s nobody but its author approved.", commit, branch, pull.Number, pull.Head.SHA)
}

func (v tagValidation) refuseReviewerPermission(login string, err error) int {
	if errors.Is(err, errReviewerNoAccess) {
		return v.refuse("Release branch approval is unconfirmed",
			"Couldn't confirm approver %q's approval of the head. GitHub returned 404 for the reviewer's repository permission. "+
				"The reviewer account may have lost access to the repository, may have been deleted, or the token may not be able "+
				"to read that information. A reviewer with write access must approve the head.", login)
	}
	return v.refuse("Release branch reviewer permission is unavailable",
		"Couldn't read repository permission for reviewer %q: %v. The approval can't be counted without "+
			"confirming write, maintain or admin permission.", login, err)
}

func (v tagValidation) reviewerRole(repo, login string) (string, error) {
	if cached, ok := v.reviewerPermissions[login]; ok {
		return cached.role, cached.err
	}
	var answer struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
	}
	err := v.api(repo, "collaborators/"+login+"/permission", false, &answer)
	if err != nil && strings.Contains(err.Error(), "HTTP 404") {
		err = fmt.Errorf("%w: %v", errReviewerNoAccess, err)
	}
	role := answer.Permission
	if role == "" {
		role = answer.RoleName
	}
	if err == nil && role == "" {
		err = errors.New("GitHub's answer has neither permission nor role_name")
	}
	v.reviewerPermissions[login] = repositoryPermission{role: role, err: err}
	return role, err
}

func (v tagValidation) fastForwarded(repo, branch, commit string, pulls []pullRequest, tagged bool) (int, error) {
	for i, p := range pulls {
		if !v.fastForwardCandidate(branch, commit, p, tagged) {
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

func (v tagValidation) fastForwardCandidate(branch, commit string, p pullRequest, tagged bool) bool {
	if p.MergedAt == nil || p.Base.Ref != branch || p.Head.SHA == "" || !v.onOwnHistory(p.Head.SHA, "origin/"+branch) {
		return false
	}
	if tagged && commit != p.Head.SHA {
		return false
	}
	_, err := v.git("merge-base", "--is-ancestor", commit, p.Head.SHA)
	return err == nil
}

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
