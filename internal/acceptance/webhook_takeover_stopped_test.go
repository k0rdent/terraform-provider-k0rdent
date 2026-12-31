package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/go-plugin"
)

const webhookCollection = "/v1/regions/global/notifications/webhooks"

var (
	webhookOldAddress = webhookType + ".old"
	webhookNewAddress = webhookType + ".new"
)

// stoppedWebhookMove is a subscription whose old row stayed in state, because
// the takeover for its new address failed.
type stoppedWebhookMove struct {
	c         *cliRun
	recorder  *pipelineRecorder
	hook      string
	id, other string
	place     webhookMove
}

// webhookMove holds the old and new addresses of a subscription. The extra
// lines go into the resources and may set `count`, `for_each`, or `provider`.
type webhookMove struct {
	oldExtra, newName, newExtra string
	from, to                    string // the addresses
	head                        string // goes before all resources
}

var plainWebhookMove = webhookMove{newName: "new", from: webhookOldAddress, to: webhookNewAddress}

// slowWebhookStep is a resource that takes a moment to create or to destroy, so
// a test can tell which of two webhook requests goes first.
func slowWebhookStep(name, when, extra string) string {
	return fmt.Sprintf(`
resource "terraform_data" %q {
%s
  provisioner "local-exec" {
%s
    command = "sleep 3"
  }
}
`, name, extra, when)
}

func (m *stoppedWebhookMove) bystander() string {
	return m.place.head + webhookAdoptions(m.hook+"-other", "", "other")
}

// moved is the configuration after the rename. extra goes into the new address.
func (m *stoppedWebhookMove) moved(extra string) string {
	return m.bystander() + webhookAdoptions(m.hook, fmt.Sprintf("  adopt_uid = %q\n%s%s", m.id, m.place.newExtra, extra), m.place.newName)
}

// putBack is the configuration from before the rename.
func (m *stoppedWebhookMove) putBack() string {
	return m.bystander() + webhookAdoptions(m.hook, m.place.oldExtra, "old")
}

// late makes the apply reach the old row before the new address.
func (m *stoppedWebhookMove) late() string {
	return m.moved("  depends_on = [terraform_data.late]\n") + slowWebhookStep("late", "", "")
}

func (m *stoppedWebhookMove) movedBlock() string {
	return fmt.Sprintf("\nmoved {\n  from = %s\n  to = %s\n}\n", m.place.from, m.place.to)
}

func stopWebhookMove(t *testing.T, hook string) *stoppedWebhookMove {
	t.Helper()
	return stopWebhookMoveAt(t, hook, plainWebhookMove)
}

// stopWebhookMoveAt stops the move at a separate resource, if the later one stays
// within the same resource: Terraform would then delete and create at once.
func stopWebhookMoveAt(t *testing.T, hook string, place webhookMove) *stoppedWebhookMove {
	t.Helper()
	fakeOnly(t, "it refuses a rotation")
	m := &stoppedWebhookMove{c: newCLIRun(t), hook: hook, place: place}
	order := func(n int, input string) string {
		return slowWebhookStep("order", "    when = destroy", fmt.Sprintf("  triggers_replace = %d\n%s", n, input))
	}
	m.c.write(m.putBack() + order(1, "  input = "+place.from+".id\n"))
	m.c.must("apply", "-auto-approve")
	m.id = webhookIDAt(t, m.c, place.from)
	m.other = m.c.cliInstance(webhookType + ".other").Attributes.ID
	m.recorder, _ = recordGeneratedCreates(t, m.c, webhookCollection)

	done := m.recorder.interceptWrite(t, http.MethodPost, webhookCollection+"/"+m.id+"/rotate", http.StatusForbidden)
	if place.newName == "old" {
		m.place = plainWebhookMove
	}
	m.c.write(m.moved("") + order(2, ""))
	m.place = place
	out, code := m.c.runCode("apply", "-auto-approve")
	done()
	if code != 1 {
		t.Fatalf("the refused takeover exited %d:\n%s", code, out)
	}
	mustSay(t, "the stopped move", out, "Error: The webhook subscription is moving to another address")
	m.requireAlive(t, m.id)
	return m
}

func (m *stoppedWebhookMove) deletes(id string) (n int) {
	for _, row := range m.recorder.snapshot() {
		if row.method == http.MethodDelete && strings.HasSuffix(row.path, "/"+id) {
			n++
		}
	}
	return n
}

func (m *stoppedWebhookMove) requireAlive(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range append(ids, m.other) {
		if _, err := readWebhookRow(id); err != nil || m.deletes(id) != 0 {
			t.Fatalf("subscription %s got %d deletes, and reading it says %v:\n%v", id, m.deletes(id), err, m.recorder.snapshot())
		}
	}
}

// requireDeleted checks that the subscription got its one delete, and the
// unrelated one none.
func (m *stoppedWebhookMove) requireDeleted(t *testing.T) {
	t.Helper()
	if n := m.deletes(m.id); n != 1 {
		t.Fatalf("subscription %s got %d deletes, want 1:\n%v", m.id, n, m.recorder.snapshot())
	}
	m.requireAlive(t)
}

// refused applies a configuration that lost the old address. The delete has to
// stop, whichever of the two addresses Terraform reaches first.
func (m *stoppedWebhookMove) refused(t *testing.T, args ...string) {
	t.Helper()
	out, code := m.c.runCode(append([]string{"apply"}, args...)...)
	if code != 1 {
		t.Fatalf("the apply after the stopped move exited %d:\n%s", code, out)
	}
	mustSay(t, "the refusal", out, "Error: The webhook subscription may still be moving to another address",
		"Nothing was deleted", "terraform state rm '<old address>'", "terraform destroy -target='<old address>'", "applying again finishes the move")
	m.requireAlive(t, m.id)
}

func (m *stoppedWebhookMove) takeOverAndDropOldRow(t *testing.T) {
	t.Helper()
	before := len(m.recorder.snapshot())
	m.refused(t, "-auto-approve")
	rotations := 0
	for _, row := range m.recorder.snapshot()[before:] {
		if !pipelineWrite(row.method, row.path) {
			continue
		}
		if row.method != http.MethodPost || row.path != webhookCollection+"/"+m.id+"/rotate" || row.status != http.StatusOK {
			t.Fatalf("the takeover sent an unexpected write: %v", row)
		}
		rotations++
	}
	if rotations != 1 {
		t.Fatalf("the takeover sent %d rotations, want 1", rotations)
	}
	for _, address := range []string{m.place.from, m.place.to} {
		if at := webhookIDAt(t, m.c, address); at != m.id {
			t.Fatalf("%s holds %s before cleanup, want %s", address, at, m.id)
		}
	}
	before = len(m.recorder.snapshot())
	mustSay(t, "the second apply", m.c.must("apply", "-auto-approve"), "sent no delete")
	for _, row := range m.recorder.snapshot()[before:] {
		if pipelineWrite(row.method, row.path) {
			t.Fatalf("the cleanup apply sent a write: %v", row)
		}
	}
	if rows := webhookRowsAt(t, m.c, m.place.from); len(rows) != 0 {
		t.Fatalf("%s still has rows %+v", m.place.from, rows)
	}
	if at := webhookIDAt(t, m.c, m.place.to); at != m.id {
		t.Fatalf("%s holds %s, want %s", m.place.to, at, m.id)
	}
}

func (m *stoppedWebhookMove) finish(t *testing.T) {
	t.Helper()
	m.c.must("plan", "-detailed-exitcode")
	m.requireAlive(t, m.id)
	m.c.must("destroy", "-auto-approve")
	m.requireDestroyed(t)
}

func (m *stoppedWebhookMove) requireDestroyed(t *testing.T) {
	t.Helper()
	if n, other := m.deletes(m.id), m.deletes(m.other); n != 1 || other != 1 {
		t.Fatalf("destroy sent %d and %d deletes, want 1 each", n, other)
	}
	requireNoManagedState(t, m.c)
}

// A takeover that failed leaves the old row in state. The next apply reaches
// its delete before the new address, and must not delete the subscription.
func TestAccWebhookSubscription_StoppedMoveKeepsIt(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*testing.T, *stoppedWebhookMove){
		"state-rm": func(t *testing.T, m *stoppedWebhookMove) {
			m.c.write(m.late())
			mustSay(t, "the plan", m.c.must("plan"), "Warning: An apply stops at the old row of this webhook subscription")
			m.refused(t, "-auto-approve")
			m.c.must("state", "rm", webhookOldAddress)
			m.c.must("apply", "-auto-approve")
			m.finish(t)
		},
		"saved-plan": func(t *testing.T, m *stoppedWebhookMove) {
			m.c.write(m.late())
			m.c.must("plan", "-out=p")
			m.refused(t, "p")
			m.c.must("state", "rm", webhookOldAddress)
			m.c.must("apply", "-auto-approve")
			m.finish(t)
		},
		"apply-again": func(t *testing.T, m *stoppedWebhookMove) {
			m.c.write(m.late())
			m.refused(t, "-auto-approve")
			// The new address took the subscription over, so the old row just goes.
			mustSay(t, "the second apply", m.c.must("apply", "-auto-approve"), "sent no delete")
			m.finish(t)
		},
		"in-order": func(t *testing.T, m *stoppedWebhookMove) {
			// With only the old address targeted, the delete must stop even though
			// the create at the new address can't start. Then apply the new address.
			m.c.write(m.moved(""))
			m.refused(t, "-auto-approve", "-parallelism=1", "-target="+webhookOldAddress)
			if at := webhookIDAt(t, m.c, webhookOldAddress); at != m.id {
				t.Fatalf("the stopped delete left %s at the old address, want %s", at, m.id)
			}
			if rows := webhookRowsAt(t, m.c, webhookNewAddress); len(rows) != 0 {
				t.Fatalf("the stopped delete left rows at the new address: %+v", rows)
			}
			m.c.must("apply", "-auto-approve", "-parallelism=1", "-target="+webhookNewAddress)
			if at := webhookIDAt(t, m.c, webhookNewAddress); at != m.id {
				t.Fatalf("the takeover left %s at the new address, want %s", at, m.id)
			}
			m.requireAlive(t, m.id)
			m.c.must("state", "rm", webhookOldAddress)
			m.c.must("apply", "-auto-approve")
			m.finish(t)
		},
		"warned-without-refresh": func(t *testing.T, m *stoppedWebhookMove) {
			// Terraform plans this as it plans a destroy, so the apply wouldn't stop.
			m.c.write(m.late())
			mustSay(t, "the plan", m.c.must("plan", "-refresh=false"), "Warning: This plan deletes a webhook subscription whose move stopped",
				"terraform state rm '<old address>'")
			m.c.must("state", "rm", webhookOldAddress)
			m.c.must("apply", "-auto-approve")
			m.finish(t)
		},
		"known-at-apply": func(t *testing.T, m *stoppedWebhookMove) {
			// The plan can't tell yet which subscription the new address names.
			m.c.write(m.bystander() + webhookAdoptions(m.hook, "  adopt_uid = terraform_data.late.output\n", "new") +
				slowWebhookStep("late", "", fmt.Sprintf("  input = %q\n", m.id)))
			m.refused(t, "-auto-approve")
			m.c.must("apply", "-auto-approve")
			m.finish(t)
		},
		"moved-block": func(t *testing.T, m *stoppedWebhookMove) {
			m.c.write(m.moved("") + m.movedBlock())
			m.c.must("apply", "-auto-approve")
			m.finish(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(t, stopWebhookMove(t, "acc-stopped-move-"+name))
		})
	}
}

// The row that stays after a stopped move never holds up a destroy.
func TestAccWebhookSubscription_StoppedMoveDestroys(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"destroy":            {"destroy", "-auto-approve"},
		"without-refresh":    {"destroy", "-auto-approve", "-refresh=false"},
		"in-order":           {"destroy", "-auto-approve", "-parallelism=1"},
		"after-a-refusal":    {"destroy", "-auto-approve"},
		"target-the-old-row": {"destroy", "-auto-approve", "-target=" + webhookOldAddress},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := stopWebhookMove(t, "acc-stopped-destroy-"+name)
			targeted := strings.HasPrefix(name, "target")
			if targeted || strings.HasPrefix(name, "after") {
				m.c.write(m.late())
				done := func() {}
				if !targeted {
					// The takeover fails again, so only the old row stays.
					done = m.recorder.interceptWrite(t, http.MethodPost, webhookCollection+"/"+m.id+"/rotate", http.StatusForbidden)
				}
				m.refused(t, "-auto-approve")
				done()
			}
			m.c.must(args...)
			if n := m.deletes(m.id); n != 1 {
				t.Fatalf("the destroy sent %d deletes of the old subscription, want 1", n)
			}
			if targeted {
				m.requireDeleted(t)
				m.c.must("destroy", "-auto-approve")
			}
			requireNoManagedState(t, m.c)
		})
	}
}

type webhookStateRow struct {
	id      string
	deposed bool
}

// webhookRowsAt has the rows of one instance, which can include a deposed copy.
func webhookRowsAt(t *testing.T, c *cliRun, address string) (rows []webhookStateRow) {
	t.Helper()
	var state struct {
		Resources []struct {
			Type, Name string
			Instances  []struct {
				Index      any `json:"index_key"`
				Deposed    string
				Attributes struct{ ID string }
			}
		}
	}
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil {
		t.Fatal(err)
	}
	for _, r := range state.Resources {
		for _, i := range r.Instances {
			at := r.Type + "." + r.Name
			if i.Index != nil {
				at += fmt.Sprintf("[%s]", mustJSON(t, i.Index))
			}
			if at == address {
				rows = append(rows, webhookStateRow{i.Attributes.ID, i.Deposed != ""})
			}
		}
	}
	return rows
}

// webhookIDAt is the subscription in the only row at an address.
func webhookIDAt(t *testing.T, c *cliRun, address string) string {
	t.Helper()
	rows := webhookRowsAt(t, c, address)
	if len(rows) != 1 || rows[0].id == "" {
		t.Fatalf("%s has the rows %+v, want one", address, rows)
	}
	return rows[0].id
}

// webhookMoves are the ways to give a subscription another address.
func webhookMoves() map[string]webhookMove {
	alias := "  provider = " + strings.SplitN(webhookType, "_", 2)[0] + ".b\n"
	return map[string]webhookMove{
		"renamed": plainWebhookMove,
		"count": {oldExtra: "  count = 1\n", newName: "new", newExtra: "  count = 1\n",
			from: webhookOldAddress + "[0]", to: webhookNewAddress + "[0]"},
		"for-each-key": {oldExtra: "  for_each = toset([\"a\"])\n", newName: "old", newExtra: "  for_each = toset([\"b\"])\n",
			from: webhookOldAddress + "[\"a\"]", to: webhookOldAddress + "[\"b\"]"},
		"alias": {oldExtra: alias, newName: "new", newExtra: alias, from: webhookOldAddress, to: webhookNewAddress,
			head: fmt.Sprintf("provider %[1]q {}\nprovider %[1]q {\n  alias = \"b\"\n}\n", strings.SplitN(webhookType, "_", 2)[0])},
	}
}

// The delete stops for each kind of move, and the move finishes on the next apply.
func TestAccWebhookSubscription_StoppedMoveOfEachKind(t *testing.T) {
	t.Parallel()
	for name, place := range webhookMoves() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := stopWebhookMoveAt(t, "acc-stopped-kind-"+name, place)
			m.c.write(m.late())
			m.takeOverAndDropOldRow(t)
			m.finish(t)
		})
	}
}

// The new address waits for the old row's delete here, so the move can't finish by
// itself. Each apply stops until the printed step, and a destroy doesn't.
func TestAccWebhookSubscription_StoppedMoveWaitsForTheOldRow(t *testing.T) {
	t.Parallel()
	place := webhookMove{oldExtra: "  count = 1\n", newName: "new", from: webhookOldAddress + "[0]", to: webhookNewAddress}
	for name, finish := range map[string]func(*testing.T, *stoppedWebhookMove){
		"state-rm": func(t *testing.T, m *stoppedWebhookMove) {
			m.refused(t, "-auto-approve")
			m.refused(t, "-auto-approve")
			m.c.must("state", "rm", place.from)
			m.c.must("apply", "-auto-approve")
			if at := webhookIDAt(t, m.c, place.to); at != m.id {
				t.Fatalf("%s holds %s, want %s", place.to, at, m.id)
			}
			m.finish(t)
		},
		"destroy": func(t *testing.T, m *stoppedWebhookMove) {
			m.c.must("destroy", "-auto-approve")
			m.requireDestroyed(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := stopWebhookMoveAt(t, "acc-stopped-waits-"+name, place)
			m.c.write(m.moved("  depends_on = ["+webhookOldAddress+"]\n") +
				webhookAdoptions(m.hook, "  count = 0\n", "old"))
			finish(t, m)
		})
	}
}

// Both addresses hold the subscription after the retry. Terraform refreshes and
// deletes the two rows in any order, so this runs often enough to meet each.
func TestAccWebhookSubscription_StoppedMoveDestroysBothRows(t *testing.T) {
	t.Parallel()
	for i := range 16 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			m := stopWebhookMove(t, fmt.Sprintf("acc-stopped-both-%d", i))
			m.c.write(m.late())
			m.refused(t, "-auto-approve")
			if old, moved := webhookIDAt(t, m.c, webhookOldAddress), webhookIDAt(t, m.c, webhookNewAddress); old != moved {
				t.Fatalf("the rows hold %s and %s, want one subscription", old, moved)
			}
			m.c.must("destroy", "-auto-approve")
			m.requireDestroyed(t)
		})
	}
}

// Another alias is another provider process, which can't see this delete.
func TestAccWebhookSubscription_StoppedMoveToAnotherAlias(t *testing.T) {
	t.Parallel()
	m := stopWebhookMoveAt(t, "acc-stopped-other-alias", webhookMoves()["alias"])
	m.place.newExtra = ""
	m.c.write(m.late())
	m.refused(t, "-auto-approve")
	m.c.must("state", "rm", webhookOldAddress)
	m.c.must("apply", "-auto-approve")
	m.finish(t)
}

func TestAccWebhookSubscription_FinishStoppedMoveAcrossAliases(t *testing.T) {
	t.Parallel()
	place := webhookMoves()["alias"]
	place.newExtra = ""
	m := stopWebhookMoveAt(t, "acc-finish-stopped-across-aliases", place)
	m.c.write(m.late())
	m.takeOverAndDropOldRow(t)
	m.finish(t)
}

// An apply that keeps the row ends the stopped move, and sends no write. Removing
// the resource later deletes the subscription as usual.
func TestAccWebhookSubscription_StoppedMoveThenRemoved(t *testing.T) {
	t.Parallel()
	// settled applies a configuration that keeps the row, and changes nothing.
	settled := func(t *testing.T, m *stoppedWebhookMove, config string) {
		t.Helper()
		m.c.write(config)
		before := len(m.recorder.snapshot())
		m.c.must("apply", "-auto-approve")
		m.c.must("plan", "-detailed-exitcode")
		for _, row := range m.recorder.snapshot()[before:] {
			if row.method != http.MethodGet && !strings.HasSuffix(row.path, "/auth/token") {
				t.Fatalf("the apply that keeps the row sent %v", row)
			}
		}
		m.requireAlive(t, m.id)
	}
	putBack := func(t *testing.T, m *stoppedWebhookMove) { t.Helper(); settled(t, m, m.putBack()) }
	type removal struct {
		place webhookMove
		keep  func(*testing.T, *stoppedWebhookMove)
		apply []string
	}
	cases := map[string]removal{
		"without-refresh": {place: plainWebhookMove, keep: putBack, apply: []string{"-refresh=false"}},
		"saved-plan":      {place: plainWebhookMove, keep: putBack, apply: []string{"p"}},
	}
	for name, place := range webhookMoves() {
		cases["put-back-"+name] = removal{place: place, keep: putBack}
		cases["moved-block-"+name] = removal{place: place, keep: func(t *testing.T, m *stoppedWebhookMove) {
			t.Helper()
			settled(t, m, m.bystander()+webhookAdoptions(m.hook, place.newExtra, place.newName)+m.movedBlock())
		}}
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := stopWebhookMoveAt(t, "acc-stopped-removed-"+name, test.place)
			test.keep(t, m)
			m.c.write(m.bystander())
			if len(test.apply) > 0 && test.apply[0] == "p" {
				m.c.must("plan", "-out=p")
			}
			m.c.must(append([]string{"apply", "-auto-approve"}, test.apply...)...)
			m.requireDeleted(t)
			m.c.must("plan", "-detailed-exitcode")
			m.c.must("destroy", "-auto-approve")
			requireNoManagedState(t, m.c)
		})
	}
}

const createWebhookFirst = "  lifecycle {\n    create_before_destroy = true\n  }\n"

// deposedWebhook has the old copy of a create_before_destroy replacement in
// state, because another address failed to take its subscription over. current is
// the subscription that replaced it.
type deposedWebhook struct {
	*stoppedWebhookMove
	current string
}

func (m *deposedWebhook) replaced() string {
	return m.bystander() + webhookAdoptions(m.hook+"-v2", createWebhookFirst, "old")
}

func deposeWebhook(t *testing.T, hook string) *deposedWebhook {
	t.Helper()
	fakeOnly(t, "it refuses a rotation")
	m := &deposedWebhook{stoppedWebhookMove: &stoppedWebhookMove{c: newCLIRun(t), hook: hook, place: plainWebhookMove}}
	m.c.write(m.bystander() + webhookAdoptions(hook, createWebhookFirst, "old"))
	m.c.must("apply", "-auto-approve")
	m.id = webhookIDAt(t, m.c, webhookOldAddress)
	m.other = webhookIDAt(t, m.c, webhookType+".other")
	m.recorder, _ = recordGeneratedCreates(t, m.c, webhookCollection)
	done := m.recorder.interceptWrite(t, http.MethodPost, webhookCollection+"/"+m.id+"/rotate", http.StatusForbidden)
	m.c.write(m.replaced() + fmt.Sprintf("\nresource \"terraform_data\" \"src\" {\n  input = %q\n}\n", m.id) +
		webhookAdoptions(hook, "  adopt_uid = terraform_data.src.output\n", "new"))
	out, code := m.c.runCode("apply", "-auto-approve")
	done()
	if code != 1 {
		t.Fatalf("the refused takeover exited %d:\n%s", code, out)
	}
	mustSay(t, "the stopped move", out, "Error: The webhook subscription is moving to another address", "terraform import '<old address>' <current id>")
	for _, row := range webhookRowsAt(t, m.c, webhookOldAddress) {
		if !row.deposed {
			m.current = row.id
		} else if row.id != m.id {
			t.Fatalf("the deposed copy is %s, want %s", row.id, m.id)
		}
	}
	m.requireAlive(t, m.id, m.current)
	return m
}

// Terraform plans the delete of a deposed copy again during the apply, so it
// can't stop there. The plan warns, and its steps keep both subscriptions.
func TestAccWebhookSubscription_StoppedMoveOfADeposedCopy(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*testing.T, *deposedWebhook){
		"keep-both": func(t *testing.T, m *deposedWebhook) {
			mustSay(t, "the plan", m.c.must("plan"), "Warning: This plan deletes the old copy of a webhook subscription",
				"terraform state show '<old address>'", "terraform state rm '<old address>'", "terraform import '<old address>' <current id>")
			mustSay(t, "state show", m.c.must("state", "show", webhookOldAddress), m.current)
			m.c.must("state", "rm", webhookOldAddress)
			m.c.must("import", webhookOldAddress, m.current)
			m.c.must("apply", "-auto-approve")
			if old, moved := webhookIDAt(t, m.c, webhookOldAddress), webhookIDAt(t, m.c, webhookNewAddress); old != m.current || moved != m.id {
				t.Fatalf("the old address holds %s and the new one %s, want %s and %s", old, moved, m.current, m.id)
			}
			m.requireAlive(t, m.id, m.current)
			m.c.must("plan", "-detailed-exitcode")
		},
		"delete-the-copy": func(t *testing.T, m *deposedWebhook) {
			m.c.write(m.replaced())
			m.c.must("apply", "-auto-approve")
			m.requireDeleted(t)
			m.requireAlive(t, m.current)
			m.c.must("plan", "-detailed-exitcode")
		},
		"destroy": func(*testing.T, *deposedWebhook) {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := deposeWebhook(t, "acc-stopped-deposed-"+name)
			run(t, m)
			m.c.must("destroy", "-auto-approve")
			for _, id := range []string{m.id, m.current, m.other} {
				if n := m.deletes(id); n != 1 {
					t.Errorf("subscription %s got %d deletes, want 1", id, n)
				}
			}
			requireNoManagedState(t, m.c)
		})
	}
}

// Once an apply has changed the row at its old address, the move is over. A
// later removal deletes the subscription as usual.
func TestAccWebhookSubscription_StoppedMoveGivenUp(t *testing.T) {
	t.Parallel()
	m := stopWebhookMove(t, "acc-stopped-given-up")
	old := webhookAdoptions(m.hook, "", "old")
	m.c.write(m.bystander() + strings.Replace(old, "secret_wo_version = 1", "secret_wo_version = 2", 1))
	m.c.must("apply", "-auto-approve")
	m.requireAlive(t, m.id)
	m.c.write(m.bystander())
	m.c.must("apply", "-auto-approve")
	m.requireDeleted(t)
	m.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, m.c)
}

// Right after the stopped move the provider can't tell a removal from the rest of
// the move, so the apply stops. The printed command deletes the subscription.
func TestAccWebhookSubscription_StoppedMoveGivenUpAtOnce(t *testing.T) {
	t.Parallel()
	m := stopWebhookMove(t, "acc-stopped-given-up-at-once")
	m.c.write(m.bystander())
	m.refused(t, "-auto-approve")
	m.c.must("destroy", "-auto-approve", "-target="+webhookOldAddress)
	m.requireDeleted(t)
	m.c.must("plan", "-detailed-exitcode")
	m.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, m.c)
}

func TestAccWebhookSubscription_SavedMovePlanWithDifferentTempDir(t *testing.T) {
	t.Parallel()
	place := webhookMoves()["alias"]
	place.newExtra = ""
	m := stopWebhookMoveAt(t, "acc-saved-move-new-temp-dir", place)
	m.c.write(m.late())
	m.refused(t, "-auto-approve")
	for _, address := range []string{place.from, place.to} {
		if id := webhookIDAt(t, m.c, address); id != m.id {
			t.Fatalf("%s holds %s, want %s", address, id, m.id)
		}
	}

	// The old alias waits for the secret rotation at the new address.
	m.place.head = strings.Replace(place.head, `alias = "b"`, `alias = "b"`+
		"\n  delete_nonempty_projects = "+place.to+".id != \"\"", 1)
	bystander := m.bystander()
	keeper := strings.TrimPrefix(m.moved(""), bystander)
	m.c.write(bystander + strings.Replace(keeper, "secret_wo_version = 1", "secret_wo_version = 2", 1))
	m.c.must("plan", "-out=finish.tfplan")
	tmp := t.TempDir()
	m.c.addEnv("TMPDIR", tmp)
	m.c.addEnv("TMP", tmp)
	m.c.addEnv(plugin.EnvUnixSocketDir, ".")
	before := len(m.recorder.snapshot())
	mustSay(t, "saved apply", m.c.must("apply", "finish.tfplan"), "sent no delete")
	var writes []pipelineRequest
	for _, row := range m.recorder.snapshot()[before:] {
		if pipelineWrite(row.method, row.path) {
			writes = append(writes, row)
		}
	}
	if len(writes) != 1 || writes[0].method != http.MethodPost ||
		writes[0].path != webhookCollection+"/"+m.id+"/rotate" || writes[0].status != http.StatusOK {
		t.Fatalf("saved apply sent %v, want one successful secret rotation", writes)
	}
	if rows := webhookRowsAt(t, m.c, place.from); len(rows) != 0 {
		t.Fatalf("%s still has rows %+v", place.from, rows)
	}
	if id := webhookIDAt(t, m.c, place.to); id != m.id {
		t.Fatalf("%s holds %s, want %s", place.to, id, m.id)
	}
	m.finish(t)
}
