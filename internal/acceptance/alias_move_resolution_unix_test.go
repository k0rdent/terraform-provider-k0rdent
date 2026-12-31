//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccAlias_StoppedMoveAllowsDestroy(t *testing.T) {
	fakeOnly(t, "it refuses a takeover against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const dependent = `
resource "terraform_data" "fields" {
  for_each = { for key, value in k0rdent_network.a : key => value if key != "state" && value != null }
}
`
	for _, edit := range []string{"move", "restore", "move-and-replace"} {
		t.Run(edit, func(t *testing.T) {
			t.Parallel()
			id := "acc-alias-resolve-" + edit
			r := startRename(t, newCLIRun(t), k, id, "", oldAddressWaits(k, 1))
			if edit == "restore" {
				writeAliased(r.c, k.block("a", id, ""), oldAddressWaits(k, 1), dependent)
				r.c.must("apply", "-auto-approve")
				r.c.must("plan", "-detailed-exitcode")
			}
			writeAliased(r.c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0))
			end := r.apply(t, orderGates{claims: r.patches, claimFails: true}, "-auto-approve")
			end.ended(t, wantedEnd{
				code: 1, a: []heldRow{{uid: r.uid}}, live: r.uid, sent: []string{r.claims(renamedField)[0] + " answered 0"},
				says: []string{"that create failed or ended without taking it over", "Nothing was deleted, and the row stays in state"},
			})
			address := k.resource + ".a"
			if _, marked := r.c.privateState(address)["alias_move_stopped"]; !marked {
				t.Fatal("the refused delete did not leave a stopped move in state")
			}
			destroy := []string{"destroy", "-auto-approve"}
			if edit != "restore" {
				writeAliased(r.c, k.block("b", id, inAlias), fmt.Sprintf("moved {\n  from = %[1]s.a\n  to = %[1]s.b\n}\n", k.resource))
				address = k.resource + ".b"
				destroy = append(destroy, "-refresh=false")
			} else {
				writeAliased(r.c, k.block("a", id, ""), oldAddressWaits(k, 1), dependent)
				r.c.must("plan", "-destroy")
			}
			t.Log(r.c.must("apply", "-auto-approve"))
			r.order.sentNothing("resolving the stopped move")
			if got := r.c.holds(address, r.object()); got != r.uid {
				t.Fatalf("resolved row holds UID %s, want %s", got, r.uid)
			}
			if _, marked := r.c.privateState(address)["alias_move_stopped"]; marked {
				t.Fatal("the resolved row still records a stopped move")
			}
			r.c.must("plan", "-detailed-exitcode")
			if edit == "move-and-replace" {
				r.c.must("apply", "-auto-approve", "-replace="+address)
				if got := r.c.holds(address, r.object()); got == r.uid {
					t.Error("replacement kept the original object")
				}
			}
			r.c.must(destroy...)
			requireNoManagedState(t, r.c)
			awaitFakeGone(t, r.object())
		})
	}
}

func TestAccAlias_StoppedMoveWithLateUnchangedName(t *testing.T) {
	fakeOnly(t, "it refuses a takeover against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-alias-resolve-late-name"
	const original = "  display_name = \"original\"\n"
	r := startRename(t, newCLIRun(t), k, id, original, oldAddressWaits(k, 1))
	writeAliased(r.c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0))
	end := r.apply(t, orderGates{claims: r.patches, claimFails: true}, "-auto-approve")
	end.ended(t, wantedEnd{
		code: 1, a: []heldRow{{uid: r.uid}}, live: r.uid, sent: []string{r.claims(renamedField)[0] + " answered 0"},
		says: []string{"that create failed or ended without taking it over", "Nothing was deleted, and the row stays in state"},
	})
	address := k.resource + ".a"
	if _, marked := r.c.privateState(address)["alias_move_stopped"]; !marked {
		t.Fatal("the refused delete did not leave a stopped move in state")
	}
	// The platform reports the network is updating before the name resolves.
	var updating atomic.Bool
	updating.Store(true)
	upstream := r.c.endpoint()
	proxyClusterRequestsTo(t, r.c, upstream, func(resp *http.Response) error {
		if !updating.Load() {
			return nil
		}
		return editClusterRead(resp, r.object(), func(row map[string]any) int {
			row["state"] = "updating"
			return http.StatusOK
		})
	}, nil)
	t.Cleanup(func() { r.c.addEnv(provider.EnvVar("ENDPOINT"), upstream) })
	writeAliased(r.c, k.block("a", id, "  display_name = terraform_data.name.output\n"), oldAddressWaits(k, 1), `
resource "terraform_data" "name" {
  input = "original"
}
`)
	r.c.must("plan", "-out=restore.tfplan")
	r.c.must("apply", "restore.tfplan")
	updating.Store(false)
	r.order.sentNothing("resolving the stopped move")
	if got := r.c.holds(address, r.object()); got != r.uid {
		t.Fatalf("resolved row holds UID %s, want %s", got, r.uid)
	}
	if _, marked := r.c.privateState(address)["alias_move_stopped"]; marked {
		t.Fatal("the resolved row still records a stopped move")
	}
	r.c.must("plan", "-detailed-exitcode")
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, r.object())
}

func TestAccAlias_StoppedMoveCanOptOutWithoutReading(t *testing.T) {
	fakeOnly(t, "it blocks reads of the network through the fake proxy")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-alias-resolve-opt-out"
	r := startRename(t, newCLIRun(t), k, id, "", oldAddressWaits(k, 1))
	writeAliased(r.c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0))
	end := r.apply(t, orderGates{claims: r.patches, claimFails: true}, "-auto-approve")
	end.ended(t, wantedEnd{
		code: 1, a: []heldRow{{uid: r.uid}}, live: r.uid, sent: []string{r.claims(renamedField)[0] + " answered 0"},
		says: []string{"that create failed or ended without taking it over", "Nothing was deleted, and the row stays in state"},
	})
	address := k.resource + ".a"
	if _, marked := r.c.privateState(address)["alias_move_stopped"]; !marked {
		t.Fatal("the refused delete did not leave a stopped move in state")
	}
	var reads atomic.Int32
	object := r.object()
	upstream := r.c.endpoint()
	proxyClusterRequestsTo(t, r.c, upstream, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet || req.URL.Path != object {
			return false
		}
		reads.Add(1)
		http.Error(w, "network read forbidden", http.StatusForbidden)
		return true
	})
	writeAliased(r.c, strings.Replace(k.block("a", id, ""), "allow_replace = true", "allow_replace = false", 1), oldAddressWaits(k, 1))
	out, code := r.c.runCode("apply", "-refresh=false", "-auto-approve")
	r.c.addEnv(provider.EnvVar("ENDPOINT"), upstream)
	if code != 0 || reads.Load() != 0 {
		t.Fatalf("restoring the network exited %d and attempted %d network reads:\n%s", code, reads.Load(), out)
	}
	r.order.sentNothing("resolving the stopped move")
	if got := r.c.holds(address, object); got != r.uid {
		t.Fatalf("resolved row holds UID %s, want %s", got, r.uid)
	}
	if _, marked := r.c.privateState(address)["alias_move_stopped"]; marked {
		t.Fatal("the resolved row still records a stopped move")
	}
	r.c.must("plan", "-detailed-exitcode")
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, object)
}

func TestAccAlias_StoppedMoveAllowsKnownEdit(t *testing.T) {
	fakeOnly(t, "it refuses a takeover against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-alias-resolve-edit"
	const dependent = `
resource "terraform_data" "fields" {
  for_each = { for key, val in k0rdent_network.a : key => val if val != null }
}
`
	r := startRename(t, newCLIRun(t), k, id, "", oldAddressWaits(k, 1))
	writeAliased(r.c, k.block("a", id, ""), oldAddressWaits(k, 1), dependent)
	r.c.must("apply", "-auto-approve")
	writeAliased(r.c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0))
	end := r.apply(t, orderGates{claims: r.patches, claimFails: true}, "-auto-approve")
	end.ended(t, wantedEnd{
		code: 1, a: []heldRow{{uid: r.uid}}, live: r.uid, sent: []string{r.claims(renamedField)[0] + " answered 0"},
		says: []string{"that create failed or ended without taking it over", "Nothing was deleted, and the row stays in state"},
	})
	address := k.resource + ".a"
	if _, marked := r.c.privateState(address)["alias_move_stopped"]; !marked {
		t.Fatal("the refused delete did not leave a stopped move in state")
	}
	writeAliased(r.c, k.block("a", id, renamedField), oldAddressWaits(k, 1), dependent)
	r.c.must("plan", "-destroy")
	r.c.must("apply", "-auto-approve")
	if got := r.c.holds(address, r.object()); got != r.uid {
		t.Fatalf("edited network holds UID %s, want %s", got, r.uid)
	}
	if _, marked := r.c.privateState(address)["alias_move_stopped"]; marked {
		t.Fatal("the edited network still records a stopped move")
	}
	r.c.must("plan", "-detailed-exitcode")
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, r.object())
}
