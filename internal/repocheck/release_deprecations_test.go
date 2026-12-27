package repocheck

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestReleaseDispatchRequiresTaggedAPIDeprecationChecks(t *testing.T) {
	workflow := releaseCheckoutWorkflows(t)[releaseCheckoutDispatch]
	root, err := workflowRoot(releaseCheckoutDispatch, workflow)
	if err != nil {
		t.Fatal(err)
	}
	jobs := workflowMappingValue(root, "jobs")
	for _, link := range []struct{ job, needs string }{
		{"build-release-artifacts", "validate-release-tag"},
		{"verify-release-artifacts", "build-release-artifacts"},
		{"build-signed-artifacts", "verify-release-artifacts"},
	} {
		job := workflowMappingValue(jobs, link.job)
		if !workflowNeedsJob(workflowMappingValue(job, "needs"), link.needs) ||
			workflowMappingValue(job, "if") != nil || workflowMappingValue(job, "continue-on-error") != nil {
			t.Fatalf("%s must require %s to pass", link.job, link.needs)
		}
	}

	build := workflowMappingValue(jobs, "build-release-artifacts")
	permissions := workflowMappingValue(build, "permissions")
	contents := workflowMappingValue(permissions, "contents")
	if !onlyKeys(permissions, "contents") || contents == nil || contents.Value != "read" ||
		workflowMappingValue(build, "environment") != nil || workflowMappingValue(build, "defaults") != nil {
		t.Fatal("the tagged API deprecation checks must run with contents: read and no release environment")
	}
	command := taggedAPIDeprecationCommand(t, workflowMappingValue(build, "steps"))
	readme := readReleaseFixture(t, repoRoot(t), "RELEASE.md")
	if !strings.Contains(readme, "\n```bash\n"+command+"```\n") {
		t.Error("RELEASE.md must show the API deprecation command from release-dispatch.yml")
	}
	t.Run("requires a pass for every named test", func(t *testing.T) {
		checkAPIDeprecationResults(t, command)
	})
}

func taggedAPIDeprecationCommand(t *testing.T, steps *yaml.Node) string {
	t.Helper()
	if steps == nil || len(steps.Content) < 3 {
		t.Fatal("the unsigned build must check out the tag and verify its API deprecations before building")
	}
	field := func(node *yaml.Node, key string) string {
		if value := workflowMappingValue(node, key); value != nil {
			return value.Value
		}
		return ""
	}
	checkout := steps.Content[0]
	with := workflowMappingValue(checkout, "with")
	if !onlyKeys(checkout, "uses", "with") || !strings.HasPrefix(field(checkout, "uses"), "actions/checkout@") ||
		!onlyKeys(with, "ref", "persist-credentials") || field(with, "ref") != "${{ needs.validate-release-tag.outputs.tag_commit }}" ||
		field(with, "persist-credentials") != "false" {
		t.Fatal("the unsigned build must check out the validated tag commit without keeping credentials")
	}
	gate := slices.IndexFunc(steps.Content, func(step *yaml.Node) bool { return field(step, "id") == "api-deprecation-checks" })
	build := slices.IndexFunc(steps.Content, func(step *yaml.Node) bool { return field(step, "id") == "build" })
	if gate < 1 || build != gate+1 {
		t.Fatal("the unsigned build must verify API deprecations before building")
	}
	step := steps.Content[gate]
	command := field(step, "run")
	if !onlyKeys(step, "name", "id", "shell", "run") || field(step, "shell") != "bash" || command == "" {
		t.Fatal("the API deprecation step must run unconditionally in Bash from the tagged checkout")
	}
	return command
}

// Feed the workflow's Bash command Go test events without running Go or loading
// the provider. The all-pass case isolates the pipeline's exit-status check.
func checkAPIDeprecationResults(t *testing.T, command string) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required to verify the release command's result handling")
	}
	const stub = `go() {
  [[ "${GOENV:-}" == off ]] || return 2
  [[ "$#" == 7 && "$1 $2 $3 $4 $6 $7" == 'test -count=1 -json -run ./internal/k0rdent/spec ./internal/repocheck' ]] || return 2
  printf '%s\n' "$GO_TEST_EVENTS" | jq -c --arg run "$5" 'select(.Test == null or (.Test | test($run)))' || return 2
  return "$GO_TEST_STATUS"
}
`
	const module = "github.com/k0rdent/terraform-provider-k0rdent/internal/"
	required := []struct{ pkg, test string }{
		{"k0rdent/spec", "TestDeprecationInventory"},
		{"k0rdent/spec", "TestDeprecationInventoryDetectsChanges"},
		{"repocheck", "TestDeprecatedAPIUses"},
		{"repocheck", "TestDeprecatedAPIUsesDetectsNewConsumers"},
		{"repocheck", "TestDeprecatedAPIUsesRequireMappingDecisions"},
		{"repocheck", "TestDeprecatedAPIUsesTrackPagingByOperation"},
	}
	var passes []string
	for _, check := range required {
		passes = append(passes, fmt.Sprintf(`{"Action":"pass","Package":%q,"Test":%q}`, module+check.pkg, check.test))
	}
	all := strings.Join(passes, "\n")
	consumer := passes[2]
	type resultCase struct{ name, events, status, missing string }
	cases := []resultCase{
		{"all passed", all, "0", ""},
		{"renamed consumer", strings.Replace(all, `TestDeprecatedAPIUses"`, `TestDeprecatedAPIUsesRenamed"`, 1), "0", "TestDeprecatedAPIUses"},
		{"skipped consumer", strings.Replace(all, consumer, strings.Replace(consumer, `"pass"`, `"skip"`, 1), 1), "0", "TestDeprecatedAPIUses"},
		{"consumer in the wrong package", strings.Replace(all, consumer, strings.Replace(consumer, "/repocheck", "/k0rdent/spec", 1), 1), "0", "TestDeprecatedAPIUses"},
		{"no tests selected", `{"Action":"pass","Package":"` + module + `repocheck"}`, "0", "TestDeprecationInventory"},
		{"go failed after the tests passed", all, "1", ""},
	}
	for i, check := range required {
		cases = append(cases, resultCase{"missing " + check.test, strings.Replace(all, passes[i], "", 1), "0", check.test})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-c", stub+command)
			cmd.Env = append(cmd.Environ(),
				"GOENV=saved-go-settings",
				"GO_TEST_EVENTS="+tc.events,
				"GO_TEST_STATUS="+tc.status,
			)
			out, err := cmd.CombinedOutput()
			wantFailure := tc.status != "0" || tc.missing != ""
			if (err != nil) != wantFailure {
				t.Fatalf("want failure %t, got %v\n%s", wantFailure, err, out)
			}
			_, diagnostic, _ := strings.Cut(string(out), "Required API deprecation checks did not pass: ")
			if tc.missing != "" && !strings.Contains(diagnostic, `"`+tc.missing+`"`) {
				t.Errorf("missing %s from the release gate diagnostic:\n%s", tc.missing, out)
			}
		})
	}
}
