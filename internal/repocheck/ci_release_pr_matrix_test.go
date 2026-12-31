package repocheck

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

const releaseMatrixVerify = `${{ (inputs.release_sha != '' || (github.event_name == 'pull_request' && startsWith(github.base_ref, 'release-v'))) && '1' || '0' }}`

func TestCIReleasePullRequestsVerifyTheTestingMatrix(t *testing.T) {
	t.Parallel()
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Env map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	for _, step := range workflow.Jobs["testacc-records"].Steps {
		if verify, ok := step.Env["RELEASE_MATRIX_VERIFY"]; ok {
			if verify != releaseMatrixVerify {
				t.Errorf("RELEASE_MATRIX_VERIFY = %q, want %q", verify, releaseMatrixVerify)
			}
			return
		}
	}
	t.Fatal("the acceptance records job never enables matrix verification")
}
