package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// reached is where a cell ended, in the words of the table.
type reached struct {
	ownership.End
	// planned contains plan warnings. applied contains all
	// diagnostics from apply.
	planned, applied []string
	// state is the lifecycle state the object is left in.
	state string
}

// terraform is the model of Terraform, or the CLI.
type terraform interface {
	apply(ctx context.Context, row *coreRow) coreRun
	destroy(ctx context.Context, row *coreRow) coreRun
	refreshOnly(row *coreRow) coreRun
}

// run runs the cell's command.
func (w *ownedWorld) run() coreRun {
	w.t.Helper()
	var with terraform = w.core()
	if w.cli != "" {
		with = w.onTheCLI()
	}
	switch w.cell.Command {
	case ownership.Destroy, ownership.AdoptOnlyDestroy:
		return with.destroy(w.t.Context(), w.row)
	case ownership.Refresh:
		return with.refreshOnly(w.row)
	}
	return with.apply(w.t.Context(), w.row)
}

// observe runs the cell and says where it ended.
func (w *ownedWorld) observe() reached {
	w.t.Helper()
	leftover, before := "", w.liveUID()
	if w.cell.Live == ownership.Leftover {
		// This case tests the available name while the old object still exists
		// under a different name.
		leftover, before = w.at, ""
	}
	done := w.run()
	after := w.liveUID()
	if leftover != "" && after != w.uid {
		w.t.Errorf("the command touched the leftover %s", leftover)
	}
	if leftover != "" || done.row != nil && (after == "" || w.cell.Proof == ownership.Unnamed || w.cell.Kind.Name == ownership.Webhook) {
		// The new object can have an ID that the provider derived or made up, or
		// that the platform gave it.
		after = ""
		if done.row != nil {
			w.at = rowText(w.t, done.row, "id")
			after = w.liveUID()
		}
	}
	out := reached{planned: done.planWarns, applied: slices.Concat(done.applyErrs, done.applyWarn), state: w.liveState()}
	out.Exit = ownership.Succeeds
	switch {
	case len(done.planErrs) > 0:
		out.Exit = ownership.PlanFails
	case len(done.applyErrs) > 0:
		out.Exit = ownership.ApplyFails
	}
	out.Sent = w.sent()
	out.Row = w.rowAfter(done.row, before, after)
	switch after {
	case before:
		out.Object = ownership.Untouched
	case "":
		out.Object = ownership.Gone
	default:
		out.Object = ownership.New
	}
	return out
}

// sent names the writes the provider sent, in order.
func (w *ownedWorld) sent() string {
	var out []string
	for _, write := range w.p.sent() {
		method, path, _ := strings.Cut(write, " ")
		verb := map[string]string{"PATCH": "update", "DELETE": "delete"}[method]
		if method == "POST" {
			verb = path[strings.LastIndex(path, "/")+1:]
			switch path {
			case w.kind.collection:
				verb = "create"
			case w.path():
				verb = "bind"
			}
		}
		out = append(out, verb)
	}
	return strings.Join(out, ", ")
}

func (w *ownedWorld) rowAfter(row *coreRow, before, after string) ownership.RowAfter {
	w.t.Helper()
	if row == nil {
		return ownership.Dropped
	}
	bound := w.boundTo(row)
	// The object of a row can go while the command runs, if it was being deleted.
	held := bound == after || w.cell.Live == ownership.Deleting && bound == before
	switch {
	case bound == "":
		return ownership.Empty
	case held && row.tainted:
		return ownership.BoundTainted
	case held:
		return ownership.Bound
	case w.row != nil && bound == w.boundTo(w.row):
		return ownership.Kept
	}
	return ownership.BoundElsewhere
}

// differs says how the cell missed its end, or returns "".
func (w *ownedWorld) differs(got reached, want ownership.End) string {
	if got.Object == ownership.Gone && w.cell.Live == ownership.Deleting {
		got.Object = want.Object
	}
	got.Says = want.Says
	if got.End != want {
		return fmt.Sprintf("got exit=%q sent=%q row=%q object=%q, want exit=%q sent=%q row=%q object=%q",
			got.Exit, got.Sent, got.Row, got.Object, want.Exit, want.Sent, want.Row, want.Object)
	}
	if says := want.Says.Plan; !strings.Contains(strings.Join(got.planned, "\n"), says) {
		return fmt.Sprintf("no warning of the plan says %q", says)
	}
	if says := want.Says.Apply; !strings.Contains(strings.Join(got.applied, "\n"), says) {
		return fmt.Sprintf("the apply doesn't say %q", says)
	}
	if w.cell.Settles() && got.state != settledState {
		return fmt.Sprintf("the apply succeeded over an object that is %q", got.state)
	}
	return ""
}

func newTableAPI(t *testing.T) *fake.Transport {
	t.Helper()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

// TestOwnershipTable runs every possible cell against the fake API, each in
// a project of its own. Run it without the race detector with make test-case-tables.
func TestOwnershipTable(t *testing.T) {
	skipCaseTableUnderRace(t)
	t.Parallel()
	byKind := map[string][]ownership.Cell{}
	for _, cell := range ownership.Cells() {
		if cell.Impossible() == "" {
			byKind[cell.Kind.Name] = append(byKind[cell.Kind.Name], cell)
		}
	}
	for _, kind := range ownership.Kinds() {
		t.Run(kind.Name, func(t *testing.T) {
			t.Parallel()
			// A new fake reads the whole API contract, so a kind's cells share one.
			api := newTableAPI(t)
			for n, cell := range byKind[kind.Name] {
				t.Run(strings.TrimPrefix(cell.Name(), kind.Name+"/"), func(t *testing.T) {
					t.Parallel()
					api := api
					if kind.Name == ownership.Project && cell.Live == ownership.Leftover {
						// The projects for other test cases share this
						// organization. If the list changes between pages, it
						// can't reliably identify leftover objects.
						api = newTableAPI(t)
					}
					w := newOwnedWorld(t, cell, n, api)
					w.seed()
					got := w.observe()
					want, rule := cell.End()
					if miss := w.differs(got, want); miss != "" {
						t.Errorf("CELL %s => %s rule=%d plan=%q apply=%q", cell.Name(), miss, rule, got.planned, got.applied)
					}
				})
			}
		})
	}
}
