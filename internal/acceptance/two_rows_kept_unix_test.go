//go:build unix

package acceptance

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const twoRowsTitle = "Two addresses in state hold one object"

func (r *orderedRows) mainFile() string { return filepath.Join(r.c.dir, "main.tf") }

// holdTwice leaves one object in the rows of a and b, with both in the
// configuration. It returns the configuration without b, and b's block.
func holdTwice(t *testing.T, tc generatedCreateCase, name string) (r *orderedRows, alone, second string) {
	t.Helper()
	r = removeLaterRow(t, tc, name)
	text, err := os.ReadFile(r.mainFile())
	if err != nil {
		t.Fatal(err)
	}
	alone, second = string(text), formatHCL(orderedRowBlock(tc, "b", name))
	writeFile(t, r.mainFile(), alone+second)
	return r, alone, second
}

// TestAccTwoRows_BothStay has both addresses of one object in the configuration.
// Nothing changes, so a plain destroy has to go through, and an apply sends nothing.
func TestAccTwoRows_BothStay(t *testing.T) {
	fakeOnly(t, "it destroys an object two addresses hold against the fake")
	t.Parallel()
	for _, mode := range []string{"serial", "saved", "plain", "no-refresh", "advice"} {
		for _, tc := range orderedRowKinds("acc-row-both-" + mode) {
			if tc.resource == webhookType {
				continue // The takeover changed the signing secret, so a's plan isn't empty.
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r, alone, _ := holdTwice(t, tc, "acc-row-both-"+mode+"-"+tc.name)
				if mode != "advice" {
					if mode == "plain" {
						mustSay(t, "the destroy", r.c.must("destroy", "-auto-approve"), "Destroy complete!")
						r.requireDeletes(1)
						return
					}
					r.destroys(mode)
					return
				}
				said := flatText(r.c.must("apply", "-auto-approve"))
				mustSay(t, "the apply", said, "Warning: "+twoRowsTitle, r.id, r.uid, "0 added, 0 changed, 0 destroyed",
					"Take the other one out of the state, and then out of the configuration, before you plan again: terraform state rm '<address>'")
				r.requireKept()
				r.c.must("state", "rm", tc.resource+".b")
				writeFile(t, r.mainFile(), alone)
				if out := r.c.must("plan", "-detailed-exitcode"); strings.Contains(out, twoRowsTitle) {
					t.Errorf("the plan after the advice still warns:\n%s", out)
				}
				r.requireBoundUID(tc.resource+".a", r.uid)
				r.requireKept()
				r.c.must("destroy", "-auto-approve")
				r.requireDeletes(1)
			})
		}
	}
}

// TestAccTwoRows_OneChanges refuses a plan that changes or replaces either of two
// rows, whichever Terraform plans first. The refusal's ways out have to work.
func TestAccTwoRows_OneChanges(t *testing.T) {
	fakeOnly(t, "it follows advice that could delete an object")
	t.Parallel()
	for _, change := range []string{"replace-a", "replace-b", "edit"} {
		for _, tc := range orderedRowKinds("acc-row-one-" + change) {
			t.Run(tc.name+"/"+change, func(t *testing.T) {
				t.Parallel()
				r, alone, second := holdTwice(t, tc, "acc-row-one-"+change+"-"+tc.name)
				var args []string
				if row, found := strings.CutPrefix(change, "replace-"); found {
					args = []string{"-replace=" + tc.resource + "." + row}
				} else {
					edited := strings.Replace(second, "-"+tc.name+`"`, "-"+tc.name+` two"`, 1)
					if tc.resource == webhookType {
						edited = strings.Replace(second, "secret_wo_version = 1", "secret_wo_version = 2", 1)
					}
					writeFile(t, r.mainFile(), alone+edited)
				}
				tries := [][]string{{"apply"}, {"apply", serialRows}, {"apply", "-refresh=false"}}
				if len(args) == 0 {
					tries = append(tries, []string{"destroy"})
				}
				for _, try := range tries {
					try = append(append(try, "-auto-approve"), args...)
					out, code := r.c.runCode(try...)
					if code != 1 {
						t.Fatalf("terraform %v exited %d, want a refusal:\n%s", try, code, out)
					}
					mustSay(t, "the refusal", flatText(out), "Error: "+twoRowsTitle, r.id, r.uid, "This plan was refused.",
						"out of the configuration, before you plan again: terraform state rm '<address>'",
						"run `terraform destroy -refresh=false`")
					r.requireKept()
				}
				r.c.must("destroy", "-refresh=false", "-auto-approve")
				r.requireDeletes(1)
			})
		}
	}
}

// TestAccTwoRows_DefaultTagsChange changes only the provider's default tags. That
// reaches the plan of each row late, and still changes both rows.
func TestAccTwoRows_DefaultTagsChange(t *testing.T) {
	fakeOnly(t, "it holds one object at two addresses")
	t.Parallel()
	for _, tc := range orderedRowKinds("acc-row-tags") {
		if !slices.Contains([]string{clusterType, networkType, securityGroupType}, tc.resource) {
			continue // The default tags don't change its row.
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, alone, second := holdTwice(t, tc, "acc-row-tags-"+tc.name)
			writeFile(t, r.mainFile(), alone+second+"\nprovider \"k0rdent\" {\n  default_tags = { team = \"two\" }\n}\n")
			for _, try := range [][]string{{"apply"}, {"apply", serialRows}, {"apply", "-refresh=false"}, {"destroy"}} {
				out, code := r.c.runCode(append(try, "-auto-approve")...)
				if code != 1 {
					t.Fatalf("terraform %v exited %d, want a refusal:\n%s", try, code, out)
				}
				mustSay(t, "the refusal", flatText(out), "Error: "+twoRowsTitle, "This plan was refused.")
				r.requireKept()
			}
			r.c.must("destroy", "-refresh=false", "-auto-approve")
			r.requireDeletes(1)
		})
	}
}
