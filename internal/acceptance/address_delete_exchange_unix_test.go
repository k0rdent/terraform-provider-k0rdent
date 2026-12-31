//go:build unix

package acceptance

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// exchangeMove is a step of the exchange that a refusal prints, not the one for a `removed` block.
var exchangeMove = regexp.MustCompile(`terraform state mv '<(?:address [12]|unused address)>' '<(?:address [12]|unused address)>'`)

const unrefreshedExchange = "Plan again without `-refresh=false`. If an address is tainted, that plan is refused too"

// exchangeRun holds two networks, a with x and b with y, and then gives a the ID
// y and b the ID x. Each ID keeps its create token.
type exchangeRun struct {
	c        *cliRun
	recorder *pipelineRecorder
	k        adoptingKind
	x, y     string
	uids     map[string]string
}

func newExchangeRun(t *testing.T, name string, taint ...string) *exchangeRun {
	t.Helper()
	k := adoptingKinds()[0]
	c := newCLIRun(t)
	recorder, _ := recordGeneratedCreates(t, c, k.collection)
	e := &exchangeRun{c: c, recorder: recorder, k: k, x: "acc-addr-exch-" + name + "-x", y: "acc-addr-exch-" + name + "-y"}
	writeAliased(c, k.block("a", e.x, ""), k.block("b", e.y, ""))
	c.must("apply", "-auto-approve", serialRows)
	e.uids = map[string]string{e.x: fakeUID(t, k.collection+"/"+e.x), e.y: fakeUID(t, k.collection+"/"+e.y)}
	for _, label := range taint {
		c.must("taint", k.resource+"."+label)
	}
	writeAliased(c, k.block("a", e.y, ""), k.block("b", e.x, ""))
	return e
}

func (e *exchangeRun) deleted() (paths []string) {
	for _, req := range e.recorder.snapshot() {
		if req.method == http.MethodDelete {
			paths = append(paths, req.path)
		}
	}
	return paths
}

func (e *exchangeRun) requireNoDelete(what, out string) {
	e.c.t.Helper()
	if sent := e.deleted(); len(sent) > 0 {
		e.c.t.Fatalf("%s sent DELETE %v:\n%s", what, sent, out)
	}
}

// requireHeld checks that label holds the object that had id before, with the same UID.
func (e *exchangeRun) requireHeld(label, id string) {
	t := e.c.t
	t.Helper()
	address := e.k.resource + "." + label
	if got := e.c.cliInstance(address).Attributes.ID; got != id {
		t.Fatalf("%s has the ID %q, want %q", address, got, id)
	}
	if got := fakeUID(t, e.k.collection+"/"+id); got != e.uids[id] {
		t.Fatalf("%s has the UID %q, want %q", id, got, e.uids[id])
	}
}

// TestAccAddressDelete_ExchangeWithoutRefresh exchanges the IDs of two addresses,
// one of them tainted, with `-refresh=false`. The plan doesn't see the tainted
// row, so it's refused, and following the advice keeps both objects.
func TestAccAddressDelete_ExchangeWithoutRefresh(t *testing.T) {
	fakeOnly(t, "it exchanges IDs against the fake")
	t.Parallel()
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		e := newExchangeRun(t, "nr", "a")
		for _, args := range [][]string{
			{"plan", "-refresh=false", serialRows, "-out=x.tfplan"},
			{"plan", "-refresh=false"},
			{"apply", "-refresh=false", "-auto-approve"},
		} {
			out, code := e.c.runCode(args...)
			if code == 0 && args[0] == "plan" && strings.HasPrefix(args[len(args)-1], "-out=") {
				applied, exit := e.c.runCode("apply", serialRows, "x.tfplan")
				t.Fatalf("the plan without a refresh wasn't refused. Its apply exited %d and sent DELETE %v, also for %s, which wasn't tainted:\n%s\n%s",
					exit, e.deleted(), e.y, out, applied)
			}
			if code != 1 {
				t.Fatalf("terraform %v exited %d, want 1:\n%s", args, code, out)
			}
			mustSay(t, "the plan without a refresh", flatText(out), "Error: This plan may exchange the IDs of existing resources",
				unrefreshedExchange, e.x, e.y)
			e.requireNoDelete("the refused plan", out)
		}
		// The advice: plan again with a refresh, then follow that refusal's steps.
		out, code := e.c.runCode("plan")
		if code != 1 || !strings.Contains(flatText(out), "is tainted") {
			t.Fatalf("the plan with a refresh exited %d, want the refusal of a tainted exchange:\n%s", code, out)
		}
		a, b, spare := e.k.resource+".a", e.k.resource+".b", e.k.resource+".spare"
		e.c.must("state", "mv", a, spare)
		e.c.must("state", "mv", b, a)
		e.c.must("state", "mv", spare, b)
		e.c.must("untaint", b)
		out = e.c.must("apply", "-auto-approve")
		e.requireNoDelete("the apply after the advice", out)
		e.requireHeld("a", e.y)
		e.requireHeld("b", e.x)
		e.c.must("plan", "-detailed-exitcode")
		t.Log("-refresh=false refused with no request sent; after state mv and untaint, apply sent no DELETE and both UIDs stayed")
	})
	t.Run("destroy", func(t *testing.T) {
		t.Parallel()
		e := newExchangeRun(t, "nr-destroy", "a")
		e.c.must("destroy", "-auto-approve", "-refresh=false")
		for _, id := range []string{e.x, e.y} {
			if status, _, err := readFake(e.k.collection + "/" + id); status != http.StatusNotFound || err != nil {
				t.Fatalf("destroy left %s reading HTTP %d, %v", id, status, err)
			}
		}
		requireNoManagedState(t, e.c)
	})
	t.Run("new-id", func(t *testing.T) {
		t.Parallel()
		// b takes a new ID and a new address takes its old one. That's no
		// exchange, so the plan without a refresh isn't refused.
		k := adoptingKinds()[0]
		c := newCLIRun(t)
		recordGeneratedCreates(t, c, k.collection)
		x, y, z := "acc-addr-exch-new-x", "acc-addr-exch-new-y", "acc-addr-exch-new-z"
		writeAliased(c, k.block("a", x, ""), k.block("b", y, ""))
		c.must("apply", "-auto-approve", serialRows)
		c.must("taint", k.resource+".a")
		writeAliased(c, k.block("a", x, ""), k.block("b", z, ""), k.block("c", y, ""))
		if out := c.must("plan", "-refresh=false", serialRows); strings.Contains(flatText(out), unrefreshedExchange) {
			t.Fatalf("the plan refused a new ID:\n%s", out)
		}
	})
}

// refusedUnseenExchange checks that a plan with the supplied arguments refuses
// the exchange. It then plans with a refresh and checks that the refusal
// includes commands for exchanging the state entries.
func refusedUnseenExchange(t *testing.T, c *cliRun, args []string) []string {
	t.Helper()
	out, code := c.runCode(append([]string{"plan"}, args...)...)
	if code != 1 || !strings.Contains(flatText(out), unrefreshedExchange) {
		t.Fatalf("terraform plan %v exited %d, want the refusal of an exchange without a refresh:\n%s", args, code, out)
	}
	out, code = c.runCode("plan")
	if code != 1 || !strings.Contains(flatText(out), "is tainted") {
		t.Fatalf("terraform plan exited %d, want the refusal of a tainted exchange:\n%s", code, out)
	}
	commands := exchangeMove.FindAllString(out, -1)
	if len(commands) != 3 {
		t.Fatalf("the refusal has the commands %q, want three:\n%s", commands, out)
	}
	return commands
}

// TestAccAddressDelete_ExchangeAllTainted shows that an exchange of tainted rows
// deletes nothing that the steps in the guide keep. After the `terraform state mv`
// steps, Terraform still replaces both tainted objects, and the provider can't
// tell such an exchange from two tainted rows that keep their IDs.
func TestAccAddressDelete_ExchangeAllTainted(t *testing.T) {
	fakeOnly(t, "it exchanges IDs against the fake")
	t.Parallel()
	for _, how := range []string{"exchange", "state-mv"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			e := newExchangeRun(t, "all-"+how, "a", "b")
			if how == "state-mv" {
				a, b, spare := e.k.resource+".a", e.k.resource+".b", e.k.resource+".spare"
				e.c.must("state", "mv", a, spare)
				e.c.must("state", "mv", b, a)
				e.c.must("state", "mv", spare, b)
			}
			out := e.c.must("apply", "-auto-approve", serialRows)
			sent := e.deleted()
			for _, path := range sent {
				if path != e.k.collection+"/"+e.x && path != e.k.collection+"/"+e.y {
					t.Fatalf("sent DELETE %s, which isn't a tainted object:\n%s", path, out)
				}
			}
			if how == "state-mv" && len(sent) != 2 {
				t.Fatalf("the state mv steps sent %d DELETEs, want both tainted objects replaced:\n%s", len(sent), out)
			}
			for label, id := range map[string]string{"a": e.y, "b": e.x} {
				if got := e.c.cliInstance(e.k.resource + "." + label).Attributes.ID; got != id {
					t.Fatalf("%s.%s has the ID %q, want %q", e.k.resource, label, got, id)
				}
			}
			e.c.must("plan", "-detailed-exitcode")
			t.Logf("%s: apply exited 0 and sent DELETE %v, only to tainted objects", how, sent)
		})
	}
}
