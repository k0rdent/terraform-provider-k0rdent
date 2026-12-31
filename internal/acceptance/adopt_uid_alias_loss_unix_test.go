//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAccAddressLoss_AdoptUID(t *testing.T) {
	fakeOnly(t, "it checks deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	for _, scenario := range []string{"remove", "replace", "force-replace"} {
		t.Run(scenario, func(t *testing.T) {
			id := "acc-address-loss-adopt-" + scenario
			c := newCLIRun(t)
			other := k.block("other", id+"-other", "")
			old := k.block("a", id, "")
			writeAliased(c, old, other)
			t.Cleanup(func() {
				// Always keep the provider configurations, but remove the user's adopt_uid edit.
				writeAliased(c)
				c.must("destroy", "-auto-approve", "-refresh=false")
			})
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, k.collection+"/"+id)
			otherUID := fakeUID(t, k.collection+"/"+id+"-other")
			deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
			replacement := ""
			args := []string{"plan", serialRows}
			if scenario == "replace" {
				replacement = k.block("a", id+"-new", "")
			}
			if scenario == "force-replace" {
				replacement = old
				args = append(args, "-replace="+k.resource+".a")
			}
			writeAliased(c, other, replacement, k.block("b", id+"-b", inAlias+"  "+adoptLine(uid)+"\n"))
			plan, code := c.runCode(append(args, "-out=adopt.tfplan")...)
			if code == 0 && !strings.Contains(plan, "This plan deletes the object in `adopt_uid`") {
				c.must("apply", serialRows, "adopt.tfplan")
				deletes(0)
				if got := fakeUID(t, k.collection+"/"+id); got != uid {
					t.Fatalf("the plan changed the object named in adopt_uid from %q to %q without warning:\n%s", uid, got, plan)
				}
			} else {
				checkAliasAdoptionPlan(t, plan, code, uid)
				withoutRefresh, noRefreshCode := c.runCode(append(args, "-refresh=false")...)
				checkAliasAdoptionPlan(t, withoutRefresh, noRefreshCode, uid)
				moved := fmt.Sprintf("moved {\n  from = %s.a\n  to = %s.b\n}\n", k.resource, k.resource)
				replacement = ""
				if scenario == "replace" {
					replacement = k.block("c", id+"-new", "")
				}
				writeAliased(c, other, replacement, k.block("b", id, inAlias+"  "+adoptLine(uid)+"\n"), moved)
				c.must("apply", "-auto-approve", serialRows)
				c.requireRow(k.resource+".b", uid, "after the move")
				deletes(0)
			}
			if got := fakeUID(t, k.collection+"/"+id+"-other"); got != otherUID {
				t.Fatalf("the unrelated object has UID %q, want %q", got, otherUID)
			}
		})
	}
}

func TestAccAddressLoss_AdoptUIDUnknownID(t *testing.T) {
	fakeOnly(t, "it checks deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	for _, oldAlias := range []string{"", inAlias} {
		t.Run(fmt.Sprintf("aliased-old=%t", oldAlias != ""), func(t *testing.T) {
			id := fmt.Sprintf("acc-address-loss-adopt-unknown-%t", oldAlias != "")
			c := newCLIRun(t)
			c.destroyOnCleanup()
			newAlias := inAlias
			if oldAlias != "" {
				newAlias = ""
			}
			writeAliased(c, k.block("a", id, oldAlias))
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, k.collection+"/"+id)
			deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
			late := fmt.Sprintf("resource \"terraform_data\" \"late\" { input = %q }\n", id+"-new")
			adopter := k.block("b", id, newAlias+"  "+adoptLine(uid)+"\n")
			adopter = strings.Replace(adopter, fmt.Sprintf("id = %q", id), "id = terraform_data.late.output", 1)
			writeAliased(c, late, adopter)
			for _, args := range [][]string{{"plan", serialRows}, {"plan", serialRows, "-refresh=false"}} {
				out := c.must(args...)
				mustSay(t, "plan with the unknown ID", flatText(out), "(known after apply)", "This plan can delete the object in `adopt_uid`", uid)
			}
			deletes(0)
		})
	}
}

func checkAliasAdoptionPlan(t *testing.T, plan string, code int, uid string) {
	t.Helper()
	switch code {
	case 0:
		mustSay(t, "the plan warning", flatText(plan), "This plan deletes the object in `adopt_uid`", uid, "Applying this plan deletes the existing object", "moved")
	case 1:
		mustSay(t, "the refusal", flatText(plan), "This plan would delete the object in `adopt_uid`", uid, "terraform destroy -refresh=false", "moved")
	default:
		t.Fatalf("plan exited %d:\n%s", code, plan)
	}
}
