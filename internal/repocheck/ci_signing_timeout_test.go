package repocheck

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestCISigningKeyHasTimeToFinish(t *testing.T) {
	t.Parallel()
	var workflow struct {
		Jobs struct {
			ReleaseValidation struct {
				Timeout int `yaml:"timeout-minutes"`
				Steps   []struct {
					Run string `yaml:"run"`
					If  string `yaml:"if"`
				}
			} `yaml:"release-validation"`
		}
	}
	if err := yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs.ReleaseValidation
	for _, step := range job.Steps {
		if step.Run == "make signing-key-check-test" && step.If == "" {
			if job.Timeout <= 30 {
				t.Errorf("release-validation gets %d minutes and the signing key test alone can use 30", job.Timeout)
			}
			return
		}
	}
	t.Fatal("release-validation must always run the signing key test when selected")
}
