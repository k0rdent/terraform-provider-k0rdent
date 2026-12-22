package repocheck

import (
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	mainPushIf   = "github.event_name == 'push' && github.ref == 'refs/heads/main'"
	noReleaseIf  = "inputs.release_sha == '' && "
	cacheReadIf  = noReleaseIf + "(github.event_name == 'pull_request' || (" + mainPushIf + "))"
	cacheWriteIf = noReleaseIf + mainPushIf + " && steps.go-cache.outputs.cache-hit != 'true'"
)

// Use the decoded step condition so a comment can't stand in for a guard.
// The release caller passes release_sha. A called workflow sees its caller's
// event, so testing for the workflow_call event would leave a gap.
func workflowCacheProblems(w workflowFiles, report reportFunc) {
	for _, name := range []string{"ci.yml", "release-dispatch.yml", "release-signing-check.yml"} {
		raw, ok := w.workflow(name)
		if !ok {
			continue
		}
		var doc struct{ Jobs map[string]releaseDispatchJob }
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			report("%s: can't read cache steps: %v", name, err)
			continue
		}
		for job, config := range doc.Jobs {
			for _, step := range config.Steps {
				action, _, _ := strings.Cut(step.Uses, "@")
				switch action {
				case "actions/setup-go":
					if step.With["cache"] != "false" {
						report("%s: %s lets setup-go restore and save a cache in a release run", name, job)
					}
				case "golangci/golangci-lint-action":
					if step.With["skip-cache"] != "true" {
						report("%s: %s lets golangci-lint cache in a release run", name, job)
					}
				case "actions/cache/restore":
					if name != "ci.yml" || step.If != cacheReadIf {
						report("%s: %s can restore a cache in the release gate or on a release branch push", name, job)
					}
				case "actions/cache/save":
					if name != "ci.yml" || step.If != cacheWriteIf {
						report("%s: %s can save a cache outside a direct push to main", name, job)
					}
				case "actions/cache":
					report("%s: %s uses a cache that restores and saves together", name, job)
				}
			}
		}
	}
}
