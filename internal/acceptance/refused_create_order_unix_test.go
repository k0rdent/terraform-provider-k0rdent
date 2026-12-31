//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

// TestAccRename_RefusedCreateLosesTheObject proves what the guide says about a
// rename without `moved`: if a value known only during the apply is refused, the
// delete at the old address still goes out, whichever of the two comes first.
func TestAccRename_RefusedCreateLosesTheObject(t *testing.T) {
	fakeOnly(t, "it loses an object on purpose")
	t.Parallel()
	const wait = "  provisioner \"local-exec\" {\n    command = \"sleep 3\"\n%s  }\n"
	for _, k := range adoptingKinds() {
		for _, late := range []string{"token", "precondition", "id"} {
			for _, first := range []string{"create", "delete"} {
				t.Run(k.name+"/"+late+"/"+first+"-first", func(t *testing.T) {
					t.Parallel()
					id := "acc-refused-" + k.name + "-" + late + "-" + first
					old, beside := k.block("a", id, ""), k.block("c", id+"-beside", "")
					// Terraform destroys what depended on a before a, so replacing this holds the delete back.
					hold := func(run, needs string) string {
						return fmt.Sprintf("resource \"terraform_data\" \"hold\" {\n  triggers_replace = %q\n%s"+wait+"}\n", run, needs, "    when = destroy\n")
					}
					lateWait := ""
					before, after := hold("one", "  depends_on = ["+k.resource+".a]\n"), hold("two", "")
					slow := "terraform_data.hold: Destruction complete"
					if first == "delete" {
						before, after = "", ""
						lateWait = fmt.Sprintf(wait, "")
						slow = "terraform_data.late: Creation complete"
					}
					value := fmt.Sprintf("resource \"terraform_data\" \"late\" {\n  input = \" \"\n%s\n}\n", lateWait)
					refusal := "not ready yet"
					renamed := k.block("b", id, "  lifecycle {\n    precondition {\n      condition     = terraform_data.late.output == \"ready\"\n      error_message = \""+refusal+"\"\n    }\n  }\n")
					if late == "token" {
						renamed = strings.Replace(k.block("b", id, ""), fmt.Sprintf("create_token = %q", "token-"+id), "create_token = terraform_data.late.output", 1)
						refusal = "create_token = terraform_data.late.output"
					}
					if late == "id" {
						value = strings.Replace(value, `input = " "`, fmt.Sprintf("input = %q", id), 1)
						renamed = strings.Replace(renamed, fmt.Sprintf("id = %q", id), "id = terraform_data.late.output", 1)
					}
					c := newCLIRun(t)
					c.destroyOnCleanup()
					writeAliased(c, old, beside, before)
					c.must("apply", "-auto-approve")
					besideUID := c.holds(k.resource+".c", k.collection+"/"+id+"-beside")

					writeAliased(c, renamed, beside, value, after)
					mustSay(t, "the plan", flatText(c.must("plan")), "at another address, also under another provider alias, don't apply it.")
					out, code := c.runCode("apply", "-auto-approve")
					if code != 1 {
						t.Fatalf("the apply exited %d, want a refused create:\n%s", code, out)
					}
					mustSay(t, "the apply", flatText(out), "Error: ", refusal, slow)
					late, gone := strings.Index(out, slow), strings.Index(out, k.resource+".a: Destroying...")
					if gone < 0 || (gone < late) != (first == "delete") {
						t.Errorf("the delete isn't in the order this case is for:\n%s", out)
					}
					if strings.Contains(out, k.resource+".b: Creating...") {
						t.Errorf("the provider started the create:\n%s", out)
					}
					if live := k.object(t, id); live != "" {
						t.Errorf("the object is still there as %s, and the guide says it's gone", live)
					}
					if got := c.holds(k.resource+".c", k.collection+"/"+id+"-beside"); got != besideUID {
						t.Errorf("c holds %s, want its own object %s", got, besideUID)
					}
					writeAliased(c, beside) // The cleanup's destroy can't validate the refused value.
				})
			}
		}
	}
}
