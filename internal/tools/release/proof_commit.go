package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const proofDirectory = "ci/real-api/release-proof/"

func verifyProofCommitCommand(args []string, e env, dir string, query gh, stdout, stderr *cliout.Writer) int {
	if len(args) != 2 {
		stderr.Println("usage: release proof-commit TAG_COMMIT PROOF_COMMIT")
		return 2
	}
	v := proofCommitVerification{dir: dir, repo: e["GITHUB_REPOSITORY"], actor: e["GITHUB_ACTOR"], query: query,
		acceptWait: e[acceptWaitingHardware] == "1"}
	if err := v.verify(args[0], args[1]); err != nil {
		stderr.Printf("release proof: %v\n", err)
		return 1
	}
	stdout.Printf("Signed kind and hardware receipts cover commit %s.\n", args[0])
	return 0
}

type proofCommitVerification struct {
	dir        string
	repo       string
	actor      string
	query      gh
	acceptWait bool
}

func (v proofCommitVerification) verify(tag, proof string) error {
	if !proofCommit.MatchString(tag) || !proofCommit.MatchString(proof) {
		return errors.New("expected full tag and proof commit SHAs")
	}
	if v.repo == "" || v.actor == "" {
		return errors.New("proof validation requires GITHUB_REPOSITORY and GITHUB_ACTOR")
	}
	if err := v.verifyTree(tag, proof); err != nil {
		return err
	}
	if err := v.verifySignature(proof); err != nil {
		return err
	}
	workflow, err := v.git("cat-file", "blob", tag+":.github/workflows/ci.yml")
	if err != nil {
		return fmt.Errorf("read the CI workflow from the tagged commit: %w", err)
	}
	clis, err := parseReleaseCLIs(string(workflow))
	if err != nil {
		return err
	}
	return verifyReleaseProof(tag, v.dir, clis, func(environment string) ([]byte, error) {
		return v.git("cat-file", "blob", proof+":"+proofDirectory+environment+".json")
	}, v.acceptWait)
}

func (v proofCommitVerification) git(args ...string) ([]byte, error) {
	return proofGit(v.dir, args...)
}

func releaseTree(dir, commit string) (string, error) {
	raw, err := proofGit(dir, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve the release tree: %w", err)
	}
	tree := strings.TrimSpace(string(raw))
	if !proofCommit.MatchString(tree) {
		return "", errors.New("could not read the full release tree SHA")
	}
	return tree, nil
}

func proofGit(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"--no-replace-objects"}, args...)...)
	cmd.Dir = dir
	return cmd.Output()
}

func (v proofCommitVerification) verifyTree(tag, proof string) error {
	parents, err := v.git("rev-list", "--parents", "-n", "1", proof, "--")
	if err != nil {
		return fmt.Errorf("read the proof commit and its parents: %w", err)
	}
	if !slices.Equal(strings.Fields(string(parents)), []string{proof, tag}) {
		return errors.New("the proof commit must have the tagged commit as its single parent")
	}
	if err := v.verifyBranch(proof); err != nil {
		return err
	}
	return v.verifyReceiptPaths(tag, proof)
}

func (v proofCommitVerification) verifyBranch(proof string) error {
	refs, err := v.git("for-each-ref", "--contains="+proof, "--format=%(refname)", "refs/remotes/origin/")
	if err != nil {
		return fmt.Errorf("find the proof branch: %w", err)
	}
	for _, ref := range strings.Fields(string(refs)) {
		if ref == "refs/remotes/origin/main" || ref == "refs/remotes/origin/HEAD" {
			continue
		}
		return nil
	}
	return errors.New("the proof commit must be on a fetched origin branch outside main")
}

func (v proofCommitVerification) verifyReceiptPaths(tag, proof string) error {
	diff, err := v.git("diff-tree", "--no-commit-id", "--no-renames", "--no-ext-diff", "-r", "--raw", "-z", tag, proof, "--")
	if err != nil {
		return fmt.Errorf("list changes in the proof commit: %w", err)
	}
	records := strings.Split(strings.TrimSuffix(string(diff), "\x00"), "\x00")
	if len(records) == 4 &&
		records[1] == proofDirectory+"hardware.json" && records[3] == proofDirectory+"kind.json" &&
		isReceiptAddition(records[0]) && isReceiptAddition(records[2]) {
		return nil
	}
	return errors.New("the proof commit must add only the kind and hardware receipt files")
}

func isReceiptAddition(record string) bool {
	fields := strings.Fields(record)
	return len(fields) == 5 && fields[0] == ":000000" && fields[1] == "100644" && fields[4] == "A"
}

type githubProofSignature struct {
	SHA    string `json:"sha"`
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
	Committer struct {
		Login string `json:"login"`
	} `json:"committer"`
	Commit struct {
		Verification struct {
			Verified bool   `json:"verified"`
			Reason   string `json:"reason"`
		} `json:"verification"`
	} `json:"commit"`
}

func (v proofCommitVerification) verifySignature(proof string) error {
	raw, err := v.query("api", "repos/"+v.repo+"/commits/"+proof)
	if err != nil {
		return fmt.Errorf("read the proof commit signature from GitHub: %w", err)
	}
	var signed githubProofSignature
	if err := json.Unmarshal(raw, &signed); err != nil {
		return fmt.Errorf("decode proof commit details from GitHub: %w", err)
	}
	verification := signed.Commit.Verification
	if signed.SHA != proof || !verification.Verified || verification.Reason != "valid" {
		return errors.New("GitHub did not verify the requested proof commit signature")
	}
	if !strings.EqualFold(signed.Author.Login, v.actor) || !strings.EqualFold(signed.Committer.Login, v.actor) {
		return errors.New("the proof commit's author and signer must match the release dispatcher")
	}
	return nil
}
