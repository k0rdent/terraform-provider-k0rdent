package repocheck

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestCILintChecksTheWholeTree(t *testing.T) {
	t.Parallel()
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string
				With map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	for _, step := range workflow.Jobs["lint"].Steps {
		if strings.HasPrefix(step.Uses, "golangci/golangci-lint-action@") {
			if diffOnly := step.With["only-new-issues"]; diffOnly != "" && diffOnly != "false" {
				t.Errorf("only-new-issues = %s hides findings on unchanged lines", diffOnly)
			}
			if step.With["args"] != "--timeout=5m" {
				t.Errorf("golangci-lint args = %q, want --timeout=5m", step.With["args"])
			}
			return
		}
	}
	t.Fatal("the lint job must run golangci-lint")
}
