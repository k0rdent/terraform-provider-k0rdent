//go:build unix

package acceptance

import (
	"strings"
	"testing"
)

func TestAccAddressLoss_Aliases(t *testing.T) {
	fakeOnly(t, "it checks deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	for _, removed := range []string{"a", "b"} {
		t.Run(removed, func(t *testing.T) {
			id := "acc-address-loss-alias-" + removed
			c := newCLIRun(t)
			c.destroyOnCleanup()
			a, b := k.block("a", id, ""), k.block("b", id, inAlias)
			other := k.block("other", id+"-other", "")
			writeAliased(c, a, other)
			c.must("apply", "-auto-approve")
			before := k.object(t, id)
			otherUID := fakeUID(t, k.collection+"/"+id+"-other")
			writeAliased(c, a, b, other)
			applySavedAliasSharing(c)
			requireShared(t, c, k, id, before)
			const warning = "This plan deletes an object that two provider aliases hold"

			stays := b
			if removed == "b" {
				stays = a
			}
			writeAliased(c, stays, other)
			plan := c.must("plan", serialRows, "-out=remove.tfplan")
			if strings.Contains(plan, warning) {
				mustSay(t, "the plan warning", flatText(plan), id, "applying this plan deletes it for that address too", "terraform state rm")
				mustSay(t, "the plan without refresh", c.must("plan", serialRows, "-refresh=false"), warning)
				c.must("state", "rm", k.resource+"."+removed)
				c.must("apply", "-auto-approve", serialRows)
			} else {
				c.must("apply", serialRows, "remove.tfplan")
			}
			if got := k.object(t, id); got != before {
				t.Fatalf("removing %s changed the shared object from %q to %q:\n%s", removed, before, got, plan)
			}
			if got := fakeUID(t, k.collection+"/"+id+"-other"); got != otherUID {
				t.Fatalf("the unrelated object has UID %q, want %q", got, otherUID)
			}
			if destroy := c.must("plan", "-destroy", "-refresh=false"); strings.Contains(destroy, warning) {
				t.Fatalf("the final destroy plan without refresh warned about a shared object:\n%s", destroy)
			}
			if destroy := c.must("destroy", "-auto-approve"); strings.Contains(destroy, warning) {
				t.Fatalf("the final destroy warned about a shared object:\n%s", destroy)
			}
			requireNoManagedState(t, c)
		})
	}
}

func TestAccAddressLoss_AliasReplacement(t *testing.T) {
	fakeOnly(t, "it checks deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	for _, scenario := range []string{"replace", "force-replace"} {
		t.Run(scenario, func(t *testing.T) {
			id := "acc-address-loss-alias-" + scenario
			c := newCLIRun(t)
			t.Cleanup(func() { c.must("destroy", "-auto-approve", "-refresh=false") })
			a, b := k.block("a", id, ""), k.block("b", id, inAlias)
			writeAliased(c, a)
			c.must("apply", "-auto-approve")
			before := k.object(t, id)
			writeAliased(c, a, b)
			applySavedAliasSharing(c)
			requireShared(t, c, k, id, before)
			args := []string{"plan", serialRows, "-out=replace.tfplan"}
			if scenario == "replace" {
				writeAliased(c, k.block("a", id+"-new", ""), b)
			} else {
				args = append(args, "-replace="+k.resource+".a")
			}
			out, code := c.runCode(args...)
			if scenario == "replace" && code != 0 {
				t.Fatalf("the plan of an ID change exited %d, want a warning:\n%s", code, out)
			}
			switch code {
			case 0:
				mustSay(t, "the replacement warning", flatText(out), "A replacement can delete an object that two provider aliases hold", id, "terraform state rm")
			case 1:
				mustSay(t, "the replacement refusal", flatText(out), "A replacement can delete an object that two provider aliases hold", id, "terraform destroy -refresh=false")
			default:
				t.Fatalf("plan exited %d:\n%s", code, out)
			}
		})
	}
}

func TestAccAddressLoss_DeposedCopyWithoutRefresh(t *testing.T) {
	fakeOnly(t, "it resumes a stopped replacement against the fake")
	t.Parallel()
	const id = "acc-address-loss-deposed-no-refresh"
	tc := orderedRowKinds(id)[0]
	r := stopOrderedReplacement(t, tc, id)
	r.c.must("plan", serialRows)
	out := r.c.must("apply", "-auto-approve", "-refresh=false", serialRows)
	if strings.Contains(out, "two provider aliases") {
		t.Fatalf("one provider alias produced a warning about two:\n%s", out)
	}
	r.requireKept()
	r.c.must("destroy", "-auto-approve", serialRows)
	r.requireDeletes(1)
}

func TestAccAddressLoss_ReplacementWithoutRefresh(t *testing.T) {
	fakeOnly(t, "it replaces an object under one provider alias against the fake")
	t.Parallel()
	const id = "acc-address-loss-replace-no-refresh"
	tc := orderedRowKinds(id)[0]
	r := newOrderedRows(t, tc)
	r.c.addEnv("TF_VAR_create_token", id)
	address := tc.resource + ".test"
	fields := inAlias + "  id = \"" + id + "\"\n" + tc.fields + "  lifecycle {\n    create_before_destroy = true\n  }\n"
	writeAliased(r.c, generatedCreateConfig(tc.resource, id, fields, true))
	r.c.must("apply", "-auto-approve", serialRows)
	r.recordObject(tc.collection, address)
	out := r.c.must("apply", "-auto-approve", "-refresh=false", serialRows, "-replace="+address)
	if strings.Contains(out, "two provider aliases") {
		t.Errorf("one provider alias produced a warning about two:\n%s", out)
	}
	mustSay(t, "the replacement", out, address+" will be replaced")
	r.requireKept()
	r.requireBoundUID(address, r.uid)
}
