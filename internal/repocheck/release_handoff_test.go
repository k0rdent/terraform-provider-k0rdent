package repocheck

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type releaseDispatchJob struct {
	Needs yaml.Node
	Uses  string
	If    string
	With  map[string]string
	Env   map[string]string
	Steps []struct {
		ID, Uses, Run, If string
		Env               map[string]string
		With              map[string]string
	}
}

func (job releaseDispatchJob) needs(name string) bool {
	return workflowNeedsJob(&job.Needs, name)
}

func releaseDispatchJobs(t *testing.T) map[string]releaseDispatchJob {
	t.Helper()
	var workflow struct {
		Jobs map[string]releaseDispatchJob
	}
	if err := yaml.Unmarshal([]byte(readReleaseFixture(t, repoRoot(t), ".github/workflows/release-dispatch.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow.Jobs
}

func TestReleaseArchiveVerificationUsesValidatedCommit(t *testing.T) {
	jobs := releaseDispatchJobs(t)
	for job, verifier := range map[string]string{
		"verify-release-artifacts": "verify",
		"build-signed-artifacts":   "validate-signed",
	} {
		t.Run(job, func(t *testing.T) {
			hasCheckout, hasVerifier := false, false
			for _, step := range jobs[job].Steps {
				if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["ref"] == "${{ github.workflow_sha }}" {
					hasCheckout = step.With["fetch-depth"] == "0"
				}
				if step.ID == verifier {
					hasVerifier = step.Env["TAG_COMMIT"] == "${{ needs.validate-release-tag.outputs.tag_commit }}" &&
						strings.Contains(step.Run, `"${TAG_COMMIT:?Missing validated tag commit}"`)
				}
			}
			if !hasCheckout {
				t.Error("the workflow checkout must fetch the validated commit's history")
			}
			if !hasVerifier {
				t.Error("the verifier must require the validated tag commit")
			}
		})
	}
}

func TestReleaseDispatchSeparatesBuildVerificationAndSigning(t *testing.T) {
	jobs := releaseDispatchJobs(t)
	build := jobs["build-release-artifacts"]
	verify := jobs["verify-release-artifacts"]
	sign := jobs["build-signed-artifacts"]
	if !verify.needs("build-release-artifacts") || !sign.needs("verify-release-artifacts") {
		t.Errorf("release signing must depend on verification of the build artifact")
	}
	for _, checked := range []struct {
		job    releaseDispatchJob
		source string
	}{{verify, "build-release-artifacts"}, {sign, "verify-release-artifacts"}} {
		checkouts := 0
		downloads := 0
		for _, step := range checked.job.Steps {
			if strings.HasPrefix(step.Uses, "actions/checkout@") {
				checkouts++
				if step.With["ref"] != "${{ github.workflow_sha }}" {
					t.Errorf("trusted job checks out %q", step.With["ref"])
				}
			}
			if strings.HasPrefix(step.Uses, "actions/download-artifact@") {
				downloads++
				if want := "${{ needs." + checked.source + ".outputs.artifact_id }}"; step.With["artifact-ids"] != want {
					t.Errorf("trusted job downloads %q, want %q", step.With["artifact-ids"], want)
				}
			}
			if strings.Contains(step.Run, "make release\n") || strings.Contains(step.Run, "run-goreleaser.sh") {
				t.Error("trusted job runs the tagged build")
			}
		}
		if checkouts != 1 || downloads != 1 {
			t.Errorf("trusted job has %d checkouts and %d artifact downloads, want one each", checkouts, downloads)
		}
	}
	for _, step := range build.Steps {
		if strings.Contains(step.Run, "vulncheck-binary") || strings.Contains(step.Run, "check-release-binaries.sh") {
			t.Error("tagged build runs a trusted check")
		}
	}
}

func TestReleaseSigningRequiresFullCIForTheTag(t *testing.T) {
	jobs := releaseDispatchJobs(t)
	full := jobs["full-ci"]
	if full.Uses != releaseCIWorkflow || !full.needs("validate-release-tag") ||
		full.With["release_sha"] != "${{ needs.validate-release-tag.outputs.tag_commit }}" {
		t.Fatal("full CI must use the validated tag commit")
	}
	sign := jobs["build-signed-artifacts"]
	if !sign.needs("full-ci") || sign.If != "" {
		t.Fatal("signing must wait for successful full CI")
	}
}
