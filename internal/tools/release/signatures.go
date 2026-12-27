package main

import (
	"errors"
	"os/exec"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func signatureRepo(e env) string {
	if repo := e["GITHUB_REPOSITORY"]; repo != "" {
		return repo
	}
	return "k0rdent/terraform-provider-k0rdent"
}

type signatureCommit struct {
	sha, author, subject string
}

func verifySignatures(dir, revisions, repo string, query gh, out, errOut *cliout.Writer) int {
	from, to, ok := strings.Cut(revisions, "..")
	if !ok || from == "" || to == "" || strings.HasPrefix(to, ".") || strings.Contains(to, "..") {
		errOut.Printf("signatures: invalid revision range %q\n", revisions)
		return 2
	}
	path, err := execpath.Resolve("git")
	if err != nil {
		errOut.Printf("signatures: find git: %v\n", err)
		return 2
	}
	commitRange := from + "^{commit}.." + to + "^{commit}"
	// #nosec G204 -- Resolve makes the selected Git path absolute and checks it is a regular file. The range is one operand after --end-of-options and the formatting flags are fixed.
	cmd := exec.Command(path, "log", "-z", "--no-show-signature", "--format=%H%x00%an%x00%s", "--end-of-options", commitRange, "--")
	cmd.Args[0] = "git"
	cmd.Dir = dir
	raw, err := cmd.Output()
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			errOut.Printf("%s", exited.Stderr)
			return exited.ExitCode()
		}
		errOut.Printf("signatures: list commits: %v\n", err)
		return 2
	}
	if len(raw) == 0 {
		out.Printf("signatures: nothing to check in %s\n", revisions)
		return 0
	}

	fields := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	if len(fields)%3 != 0 {
		errOut.Println("signatures: Git returned an incomplete commit record")
		return 2
	}
	total := len(fields) / 3
	bad := 0
	for i := 0; i < len(fields); i += 3 {
		commit := signatureCommit{sha: fields[i], author: fields[i+1], subject: fields[i+2]}
		if !commit.verify(repo, query, out, errOut) {
			bad++
		}
	}
	out.Printf("signatures: %d of %d verified\n", total-bad, total)
	if bad != 0 {
		errOut.Printf("signatures: FAIL - %d commit(s) are not verified by GitHub against a key their author registered\n", bad)
		return 1
	}
	out.Println("signatures: PASS")
	return 0
}

func (c signatureCommit) verify(repo string, query gh, out, errOut *cliout.Writer) bool {
	answer, err := query("api", "repos/"+repo+"/commits/"+c.sha,
		"--jq", `"\(.commit.verification.verified) \(.commit.verification.reason)"`)
	if err != nil {
		errOut.Printf("  %s  verification lookup failed: %v  %s  %s\n", c.sha, err, c.author, c.subject)
		return false
	}
	verified, reason, _ := strings.Cut(strings.TrimSpace(string(answer)), " ")
	if verified == "true" {
		return true
	}
	out.Printf("::error title=Unsigned commit::%s (%s) by %s: %s\n", c.sha, reason, c.author, c.subject)
	errOut.Printf("  %s  %s  %s  %s\n", c.sha, reason, c.author, c.subject)
	return false
}
