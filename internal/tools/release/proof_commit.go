package main

import (
	"encoding/json"
	"errors"
	"fmt"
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
	notes, err := v.verify(args[0], args[1], e["RELEASE_TAG"])
	if err == nil && e["GITHUB_OUTPUT"] != "" {
		err = writeHardwareNotesOutput(e, notes)
	}
	if err != nil {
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

func (v proofCommitVerification) verify(commit, proof, release string) (string, error) {
	if !proofCommit.MatchString(commit) || !proofCommit.MatchString(proof) {
		return "", errors.New("expected full tag and proof commit SHAs")
	}
	if v.repo == "" || v.actor == "" {
		return "", errors.New("proof validation requires GITHUB_REPOSITORY and GITHUB_ACTOR")
	}
	if err := v.verifyTree(commit, proof); err != nil {
		return "", err
	}
	if err := v.verifySignature(proof); err != nil {
		return "", err
	}
	workflow, err := proofBlob(v.dir, commit, ".github/workflows/ci.yml")
	if err != nil {
		return "", fmt.Errorf("read the CI workflow from the tagged commit: %w", err)
	}
	clis, err := parseReleaseCLIs(string(workflow))
	if err != nil {
		return "", err
	}
	hardware, err := verifyReleaseProof(commit, v.dir, release, clis, func(environment string) ([]byte, error) {
		return proofBlob(v.dir, proof, proofDirectory+environment+".json")
	}, v.acceptWait)
	if err != nil {
		return "", err
	}
	return hardware.releaseNotes(), nil
}

func writeHardwareNotesOutput(e env, notes string) error {
	body, err := json.Marshal(notes)
	if err != nil {
		return err
	}
	return writeReleaseOutputs(e, "hardware_notes=%s\n", body)
}

func (v proofCommitVerification) verifyTree(tag, proof string) error {
	onlyParent, err := proofHasOnlyParent(v.dir, proof, tag)
	if err != nil {
		return fmt.Errorf("read the proof commit and its parents: %w", err)
	}
	if !onlyParent {
		return errors.New("the proof commit must have the tagged commit as its single parent")
	}
	onBranch, err := proofOnRemoteBranch(v.dir, proof)
	if err != nil {
		return fmt.Errorf("find the proof branch: %w", err)
	}
	if !onBranch {
		return errors.New("the proof commit must be on a fetched origin branch outside main")
	}
	onlyReceipts, err := proofAddsOnlyReceipts(v.dir, tag, proof)
	if err != nil {
		return fmt.Errorf("list changes in the proof commit: %w", err)
	}
	if !onlyReceipts {
		return errors.New("the proof commit must add only the kind and hardware receipt files")
	}
	return nil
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
