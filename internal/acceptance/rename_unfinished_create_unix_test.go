//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

// TestAccRename_WarnsBeforeALateCreate renames a resource without `moved` while a
// value of the new address is known only during the apply. If that value makes
// Terraform or the provider refuse the create there, nothing stops the delete at
// the old address. So the plan has to warn, and its steps have to keep the object.
func TestAccRename_WarnsBeforeALateCreate(t *testing.T) {
	fakeOnly(t, "it follows advice that could delete an object")
	t.Parallel()
	for _, k := range adoptingKinds() {
		for _, late := range []string{"token", "precondition", "id", "derived-id"} {
			if late == "derived-id" && k.resource == clusterType {
				continue // Cluster IDs are required.
			}
			for _, way := range []string{"moved", "state-rm"} {
				t.Run(k.name+"/"+late+"/"+way, func(t *testing.T) {
					t.Parallel()
					id := "acc-late-" + k.name + "-" + late + "-" + way
					first, beside := k.block("a", id, ""), k.block("c", id+"-beside", "")
					lateInput := "token-" + id
					second := k.block("b", id, fmt.Sprintf("  lifecycle {\n    precondition {\n"+
						"      condition     = terraform_data.late.output == %q\n      error_message = \"not yet\"\n    }\n  }\n", "token-"+id))
					if late == "token" || late == "derived-id" {
						second = strings.Replace(k.block("b", id, ""), fmt.Sprintf("create_token = %q", "token-"+id), "create_token = terraform_data.late.output", 1)
					}
					idLine := fmt.Sprintf("  id = %q\n", id)
					switch late {
					case "id":
						lateInput = id
						second = strings.Replace(k.block("b", id, ""), idLine, "  id = terraform_data.late.output\n", 1)
					case "derived-id":
						first = strings.Replace(first, idLine, "", 1) + fmt.Sprintf("output \"old_id\" { value = %s.a.id }\n", k.resource)
						second = strings.Replace(second, idLine, "", 1)
					}
					value := fmt.Sprintf("resource \"terraform_data\" \"late\" {\n  input = %q\n}\n", lateInput)
					c := newCLIRun(t)
					c.destroyOnCleanup()
					writeAliased(c, first, beside)
					c.must("apply", "-auto-approve")
					object, besideObject := k.collection+"/"+id, k.collection+"/"+id+"-beside"
					if late == "derived-id" {
						object = k.collection + "/" + c.must("output", "-raw", "old_id")
					}
					uid, besideUID := c.holds(k.resource+".a", object), c.holds(k.resource+".c", besideObject)

					writeAliased(c, second, beside, value)
					said := flatText(c.must("plan"))
					mustSay(t, "the plan", said, "If this plan also destroys or replaces the "+strings.ReplaceAll(k.name, "-", " ")+" at another address, also under another provider alias, don't apply it.",
						"Add a `moved` block from that address to this one, and plan again",
						"if the next plan still destroys or replaces it",
						"\"Two addresses for one object\" of the guide \"Known limitations\"")
					if late == "id" || late == "derived-id" {
						mustSay(t, "the plan", said, "The ID is known only at apply", "A delete at another address can still go ahead if this create is refused.",
							"If the move still plans a replacement, set `id` to the existing ID and plan again.")
					}

					rows := []string{k.resource + ".a", k.resource + ".b", k.resource + ".c"}
					if way == "moved" {
						if late == "id" {
							second = strings.Replace(second, "  id = terraform_data.late.output\n", idLine, 1)
						}
						writeAliased(c, second, beside, value, fmt.Sprintf("moved {\n  from = %[1]s.a\n  to   = %[1]s.b\n}\n", k.resource))
					} else {
						c.must("state", "rm", k.resource+".a")
					}
					keepsObjects(t, c, rows...)
					c.must("apply", "-auto-approve")
					if got := c.holds(k.resource+".b", object); got != uid {
						t.Errorf("b holds %s, want the first object %s", got, uid)
					}
					if got := c.holds(k.resource+".c", besideObject); got != besideUID {
						t.Errorf("c holds %s, want its own object %s", got, besideUID)
					}
					if out := c.must("plan"); !strings.Contains(out, "No changes.") {
						t.Errorf("the last plan isn't empty:\n%s", out)
					}
					c.must("destroy", "-auto-approve")
					for _, gone := range []string{object, besideObject} {
						if status, _, err := readFake(gone); err != nil || status != 404 {
							t.Errorf("the destroy left %s: %d %v", gone, status, err)
						}
					}
				})
			}
		}
	}
}
