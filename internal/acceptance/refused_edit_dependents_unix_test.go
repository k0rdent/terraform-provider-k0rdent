//go:build unix

package acceptance

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// Terraform replaces a dependent that follows the edited value before it asks
// the provider for the refused update. Only the plan can say so in time.
func TestAccRefusedEdit_PlanWarnsAboutDependents(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it needs the fake's ClusterType versions")
	const says = "Terraform deletes that first, and the refusal doesn't bring it back. In that case, don't apply this plan. Undo the edit and plan again"
	grown := boundsVersion("gpu-poolgrow", "eeeeeeee", 1)
	for name, tc := range map[string]struct{ kind, count, ref, edited, follows, summary string }{
		"count":   {clusterType, "node_count", grown, "20", "node_pool.workers.node_count", poolBoundsSummary},
		"group":   {instanceGroupType, "size", grown, "20", "node_pool.workers.size", poolBoundsSummary},
		"version": {clusterType, "node_count", versionThree, versionOne, "cluster_type", versionRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			config := func(edited, display string) string {
				ref, count, pool := tc.ref, "2", "workers"
				if tc.follows == "cluster_type" {
					ref, pool = edited, accWorkerPool
				} else {
					count = edited
				}
				return editedObject(tc.kind, "acc-dependents-"+name, ref, `"`+pool+`" = { `+tc.count+" = "+count+" }", "display_name = \""+display+"\"") + `
resource "terraform_data" "follows" {
  triggers_replace = ` + tc.kind + ".test." + tc.follows + `
}
resource "terraform_data" "beside" {
  input = ` + tc.kind + `.test.id
}
`
			}
			before := "2"
			if tc.follows == "cluster_type" {
				before = tc.ref
			}
			works := config(before, "one")
			c.write(works)
			c.must("apply", "-auto-approve")
			ids := func() string {
				return c.must("state", "show", "-no-color", "terraform_data.follows") + c.must("state", "show", "-no-color", "terraform_data.beside")
			}
			made := ids()

			c.write(config(before, "two"))
			if out := c.must("plan"); strings.Contains(strings.Join(strings.Fields(out), " "), "deletes that first") {
				t.Errorf("an ordinary edit warns about dependents:\n%s", out)
			}

			c.write(config(tc.edited, "one"))
			mustSay(t, "the plan of the refused edit", c.must("plan"), "Warning: "+tc.summary, says)
			c.write(works)
			c.step("the plan after undoing it", 0, "No changes", "plan", "-detailed-exitcode")
			if got := ids(); got != made {
				t.Errorf("undoing the edit changed a dependent:\n%s\nwas\n%s", got, made)
			}

			c.write(config(tc.edited, "one"))
			c.step("the refused apply", 1, "Error: "+tc.summary, "apply", "-auto-approve")
			rows := c.must("state", "list")
			if strings.Contains(rows, "terraform_data.follows") || !strings.Contains(rows, "terraform_data.beside") {
				t.Errorf("Terraform no longer deletes the dependent first, so the warning is wrong:\n%s", rows)
			}
			c.step("destroy with the edit still there", 0, "", "destroy", "-auto-approve")
		})
	}
}
