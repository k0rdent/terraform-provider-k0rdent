package provider

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// adopts runs an `adopt_only` apply, which sends nothing and doesn't fail.
func (w *ownedWorld) adopts() {
	w.t.Helper()
	w.set(map[string]any{adoptOnlyAttribute: true})
	w.p.forget()
	w.applies()
	if got := w.sent(); got != "" {
		w.t.Fatalf("the `adopt_only` apply sent %q", got)
	}
}

// holds checks that the row is untainted, records uid, and refers to a cluster
// that still exists.
func (w *ownedWorld) holds(uid string) {
	w.t.Helper()
	if w.row == nil || w.row.tainted || w.boundTo(w.row) != uid {
		w.t.Fatalf("want an untainted row for %s, got %+v", uid, w.row)
	}
	w.keeps(uid)
}

func (w *ownedWorld) holdsNothing() {
	w.t.Helper()
	if w.row == nil || w.row.tainted || w.boundTo(w.row) != "" {
		w.t.Fatalf("want an empty row, got %+v", w.row)
	}
}

// skippingRefresh names the two ways to plan.
var skippingRefresh = map[string]bool{"refreshed": false, "with -refresh=false": true}

// TestOwnershipAdoptOnly_TaintedRow checks the default replacement order. With
// `adopt_only`, the delete releases the tainted row and the create records the
// same cluster again using its UID.
func TestOwnershipAdoptOnly_TaintedRow(t *testing.T) {
	t.Parallel()
	for _, proof := range []ownership.Proof{ownership.TokenProof, ownership.NoProof, ownership.OtherToken} {
		for name, skip := range skippingRefresh {
			t.Run(string(proof)+" "+name, func(t *testing.T) {
				t.Parallel()
				w := start(t, ownership.Cluster, ownership.TaintedRow, ownership.Ready, proof)
				uid := w.uid
				w.skipRefresh = skip
				w.adopts()
				w.holds(uid)
				done := w.core().destroy(t.Context(), w.row)
				if done.failed() || done.row != nil || w.liveUID() != "" {
					t.Fatalf("the teardown ended with %+v", done)
				}
			})
		}
	}
}

func TestOwnershipAdoptOnly_TaintedRowOfAGoneCluster(t *testing.T) {
	t.Parallel()
	for name, skip := range skippingRefresh {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.TaintedRow, ownership.Absent, ownership.TokenProof)
			w.skipRefresh = skip
			w.adopts()
			w.holdsNothing()
		})
	}
}

// TestOwnershipAdoptOnly_KeepsTheRowWhenAReadFails checks that a failed read
// during the create phase of replacement preserves the old row, which holds
// the only copy of the UID.
func TestOwnershipAdoptOnly_KeepsTheRowWhenAReadFails(t *testing.T) {
	t.Parallel()
	const readsBeforeTheFailure = 3
	for good := range readsBeforeTheFailure {
		t.Run(fmt.Sprintf("after %d reads", good), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.TaintedRow, ownership.Ready, ownership.NoProof)
			uid, seen := w.uid, 0
			w.set(map[string]any{adoptOnlyAttribute: true})
			w.between = func() {
				w.p.gate = func(path string) {
					if path != w.path() {
						return
					}
					if seen++; seen > good {
						w.p.refuseReadsOf(path)
					}
				}
			}
			w.p.forget()
			done := w.apply()
			if len(done.applyErrs) == 0 {
				t.Fatalf("want an error of the apply after %d reads, got %+v", seen, done)
			}
			if w.row == nil || w.boundTo(w.row) != uid {
				t.Fatalf("the row for %s is gone: %+v", uid, w.row)
			}
			if got := w.sent(); got != "" {
				t.Errorf("sent %q", got)
			}
			// The next destroy must delete the cluster, so the row must no
			// longer carry the plan's marker.
			w.p.gate, w.between = nil, nil
			w.p.allowReads()
			torn := w.core().destroy(t.Context(), w.row)
			if torn.failed() || torn.row != nil || w.liveUID() != "" {
				t.Errorf("the destroy afterwards ended with %+v", torn)
			}
		})
	}
}

// The apply reads more than the cluster itself. If one of those reads fails,
// there's no row that Terraform could taint.
func TestOwnershipAdoptOnly_SavesNoRowBesideAnError(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, ownership.TokenProof)
	w.set(map[string]any{adoptOnlyAttribute: true})
	w.between = func() { w.p.refuseReadsOf("/networking/vpcs") }
	done := w.apply()
	if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
		t.Errorf("want an error of the apply and no row, got %+v", done)
	}
	if got := w.sent(); got != "" {
		t.Errorf("sent %q", got)
	}
}

// namesAnother changes `id` to the name of another cluster.
func (w *ownedWorld) namesAnother() {
	w.set(map[string]any{"id": w.id + "-other", adoptOnlyAttribute: true, allowReplaceAttribute: true})
	w.p.forget()
}

// movesAway changes `project`, where the same `id` names another cluster.
func (w *ownedWorld) movesAway() {
	w.t.Helper()
	project := fmt.Sprintf("cell-%d-other", w.n)
	w.p.must(http.MethodPost, ownedProjects, map[string]any{"id": project, nameRegion: formalRegion})
	w.set(map[string]any{nameProject: project, adoptOnlyAttribute: true, allowReplaceAttribute: true})
	w.p.forget()
}

// refusesAnother checks the apply after namesAnother. Planning must succeed
// because `terraform destroy` starts with the same plan.
func (w *ownedWorld) refusesAnother(done coreRun, before *coreRow) {
	w.t.Helper()
	if len(done.planErrs) != 0 {
		w.t.Errorf("the plan failed: %q", done.planErrs)
	}
	if len(done.applyErrs) == 0 {
		w.t.Error("an `adopt_only` apply replaced a row by one for another cluster")
	}
	uid, held, refusal := w.boundTo(before), done.row, "`adopt_only` can't replace a cluster"
	if done.deposed != nil {
		// create_before_destroy: the create saved an empty row for the new `id`,
		// and the delete of the old row was refused.
		held, refusal = done.deposed, adoptLine(uid)
		if done.row == nil || w.boundTo(done.row) != "" {
			w.t.Errorf("want an empty row for the new `id`, got %+v", done.row)
		}
	}
	containsAll(w.t, "the refusal", strings.Join(done.applyErrs, "\n"), refusal, w.id, "nothing is created or deleted")
	if !before.tainted {
		containsAll(w.t, "the plan's warnings", strings.Join(done.planWarns, "\n"), "`adopt_only` can't replace a cluster", w.id, "The apply fails")
	}
	if got := w.sent(); got != "" {
		w.t.Errorf("sent %q", got)
	}
	if held == nil || w.boundTo(held) != uid || rowText(w.t, held, "id") != w.id || held.tainted != before.tainted {
		w.t.Errorf("want the row as it was, %+v, got %+v", before, held)
	}
	w.keeps(uid)
}

// tornDown checks that a destroy deleted the cluster and nothing else.
func (w *ownedWorld) tornDown(done coreRun) {
	w.t.Helper()
	if done.failed() || done.row != nil || done.deposed != nil || w.liveUID() != "" || w.sent() != coreDelete {
		w.t.Errorf("the destroy sent %q and ended with %+v", w.sent(), done)
	}
}

// A changed `id` or `project` names another cluster. Letting the old row go
// would lose the only record of its cluster, so the apply changes nothing. A
// destroy doesn't care about the new name.
func TestOwnershipAdoptOnly_RefusesAnotherID(t *testing.T) {
	t.Parallel()
	for changed, change := range map[string]func(*ownedWorld){"id": (*ownedWorld).namesAnother, nameProject: (*ownedWorld).movesAway} {
		for _, row := range []ownership.Row{ownership.ReadyRow, ownership.TaintedRow} {
			for name, skip := range skippingRefresh {
				t.Run(fmt.Sprintf("%s, %s, %s", changed, row, name), func(t *testing.T) {
					t.Parallel()
					w := start(t, ownership.Cluster, row, ownership.Ready, ownership.TokenProof)
					w.skipRefresh = skip
					before := w.row
					change(w)
					w.refusesAnother(w.apply(), before)
					w.p.forget()
					w.tornDown(w.core().destroy(t.Context(), w.row))
				})
			}
		}
	}
}

// TestOwnershipAdoptOnly_RefusesAnotherIDUnderTheProvidersOwn checks that
// enabling `adopt_only` on the provider still lets the cluster reject a
// change to another ID.
func TestOwnershipAdoptOnly_RefusesAnotherIDUnderTheProvidersOwn(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.ReadyRow, ownership.Ready, ownership.TokenProof)
	w.adoptOnly = true
	before := w.row
	w.namesAnother()
	w.refusesAnother(w.apply(), before)
}

// TestOwnershipAdoptOnly_EmptyRowWithoutARefresh checks that commands using
// `-refresh=false` don't treat an empty row as a cluster. A normal refresh
// removes the row.
func TestOwnershipAdoptOnly_EmptyRowWithoutARefresh(t *testing.T) {
	t.Parallel()
	empty := func(t *testing.T) *ownedWorld {
		w := start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.TokenProof)
		w.adopts()
		w.holdsNothing()
		w.skipRefresh = true
		return w
	}
	t.Run("adopt_only again", func(t *testing.T) {
		t.Parallel()
		w := empty(t)
		w.adopts()
		w.holdsNothing()
	})
	t.Run("a cluster of ours came", func(t *testing.T) {
		t.Parallel()
		w := empty(t)
		w.p.must(http.MethodPost, w.kind.collection, map[string]any{
			"id": w.id, "clusterType": w.config["cluster_type"], "tags": map[string]any{createTokenTag(): ownedToken},
		})
		w.adopts()
		w.holds(w.liveUID())
	})
	t.Run("apply", func(t *testing.T) {
		t.Parallel()
		w := empty(t)
		w.set(map[string]any{adoptOnlyAttribute: false})
		w.applies()
		if got := w.sent(); got != coreCreate {
			t.Errorf("sent %q, want one create", got)
		}
		w.settled()
	})
	t.Run("destroy", func(t *testing.T) {
		t.Parallel()
		w := empty(t)
		done := w.core().destroy(t.Context(), w.row)
		if done.failed() || done.row != nil || w.sent() != "" {
			t.Errorf("destroy ended with %+v and sent %q", done, w.sent())
		}
	})
}

// withoutUIDAttribute is a row whose UID is in its private data alone, as v0.1.0
// saves it.
func (r *coreRow) withoutUIDAttribute(t *testing.T) *coreRow {
	t.Helper()
	var values map[string]tftypes.Value
	if err := r.value.As(&values); err != nil {
		t.Fatal(err)
	}
	values["uid"] = tftypes.NewValue(tftypes.String, nil)
	out := *r
	out.value = tftypes.NewValue(r.value.Type(), values)
	return &out
}

// TestOwnershipAdoptOnly_ATaintedRowIsNotTakenForAnEmptyOne checks that the
// provider refuses deletion if only private data holds the UID. Terraform
// omits that data when deleting a tainted row, which can
// make the row look empty.
func TestOwnershipAdoptOnly_ATaintedRowIsNotTakenForAnEmptyOne(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.ReadyRow, ownership.Ready, ownership.TokenProof)
	uid := w.uid
	w.adopts()
	w.row = w.row.withoutUIDAttribute(t)
	w.row.tainted, w.skipRefresh = true, true
	w.set(map[string]any{adoptOnlyAttribute: false})
	w.p.forget()
	done := w.apply()
	containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "needs a refresh before it's replaced")
	if got := w.sent(); got != "" {
		t.Errorf("sent %q", got)
	}
	if w.row == nil {
		t.Error("the row is gone")
	}
	w.keeps(uid)
}

// TestAccOwnership_EmptyRowWithoutARefresh runs both replacement orders on the CLI.
func TestAccOwnership_EmptyRowWithoutARefresh(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH to run it on the CLI")
	}
	// The plugin server logs every request to stderr otherwise.
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	for order, createFirst := range map[string]bool{"destroy first": false, "create first": true} {
		t.Run(order, func(t *testing.T) {
			w := start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.TokenProof)
			w.createFirst, w.skipRefresh = createFirst, true
			for _, adopt := range []bool{true, true, false} {
				w.set(map[string]any{adoptOnlyAttribute: adopt})
				w.p.forget()
				done := w.onTheCLICalled(cli).apply(t.Context(), w.row)
				if done.failed() {
					t.Fatalf("the apply with adopt_only = %t failed: %q %q", adopt, done.planErrs, done.applyErrs)
				}
				w.row = done.row
				if !adopt {
					break
				}
				w.holdsNothing()
				if got := w.sent(); got != "" {
					t.Fatalf("the `adopt_only` apply sent %q", got)
				}
			}
			if got := w.sent(); got != coreCreate {
				t.Errorf("the normal apply sent %q, want one create", got)
			}
			w.holds(w.liveUID())
		})
	}
}

func (w *ownedWorld) onTheCLICalled(cli string) terraformCLI {
	w.t.Helper()
	w.cli = cli
	return w.onTheCLI()
}

// TestOwnershipAdoptOnly_ValueThePlatformDoesNotHave checks that teardown
// still works after state loss when Terraform can't unset a configured value
// the platform doesn't have yet.
func TestOwnershipAdoptOnly_ValueThePlatformDoesNotHave(t *testing.T) {
	t.Parallel()
	for _, row := range []ownership.Row{ownership.NoRow, ownership.ReadyRow} {
		t.Run(string(row), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, row, ownership.Ready, ownership.TokenProof)
			uid := w.uid
			w.set(map[string]any{"description": "not sent yet"})
			for range 2 {
				w.adopts()
				w.holds(uid)
			}
			w.set(map[string]any{adoptOnlyAttribute: false})
			w.applies()
			w.holds(uid)
			if got := w.live()["description"]; got != "not sent yet" {
				t.Errorf("the next plain apply left the description %q", got)
			}
			w.settled()
		})
	}
}

// TestOwnershipAdoptOnly_LeavesOpenChangesToAPlainApply checks that the plan
// lists differences and the next plain apply sends the changes.
func TestOwnershipAdoptOnly_LeavesOpenChangesToAPlainApply(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, ownership.TokenProof)
	uid := w.uid
	w.set(map[string]any{"display_name": "renamed", "node_pool": map[string]any{"gpu-workers": map[string]any{"node_count": 3}}})
	w.set(map[string]any{adoptOnlyAttribute: true})
	done := w.apply()
	containsAll(t, "the plan's warnings", strings.Join(done.planWarns, "\n"), "`display_name`", "`node_pool`")
	if got := w.sent(); done.failed() || got != "" {
		t.Fatalf("the `adopt_only` apply sent %q: %q %q", got, done.planErrs, done.applyErrs)
	}
	w.holds(uid)
	w.set(map[string]any{adoptOnlyAttribute: false})
	w.applies()
	w.holds(uid)
	if got := w.live()["displayName"]; got != "renamed" {
		t.Errorf("the plain apply left the name %q", got)
	}
	w.settled()
}

// A plan that can't tell whether `adopt_only` is set could delete a cluster
// that the apply must only record.
func TestOwnershipAdoptOnly_UnknownAtPlan(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.TaintedRow, ownership.Ready, ownership.TokenProof)
	uid := w.uid
	w.set(map[string]any{adoptOnlyAttribute: tftypes.UnknownValue})
	done := w.apply()
	containsAll(t, "the plan", strings.Join(done.planErrs, "\n"), "`adopt_only`", "known")
	if got := w.sent(); got != "" {
		t.Errorf("sent %q", got)
	}
	w.keeps(uid)
}

// TestOwnershipAdoptOnly_UnderTheProvidersOwn checks that cluster adoption
// still works when provider-level `adopt_only` blocks creates,
// replacements, and deletes.
func TestOwnershipAdoptOnly_UnderTheProvidersOwn(t *testing.T) {
	t.Parallel()
	for _, row := range []ownership.Row{ownership.NoRow, ownership.TaintedRow} {
		t.Run(string(row), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, row, ownership.Ready, ownership.TokenProof)
			w.adoptOnly = true
			w.adopts()
			w.holds(w.uid)
			w.set(map[string]any{adoptOnlyAttribute: false, "id": w.id + "-new"})
			w.row = nil
			if done := w.apply(); len(done.planErrs) == 0 || w.sent() != "" {
				t.Errorf("a create without the cluster's own `adopt_only` got %+v and sent %q", done, w.sent())
			}
		})
	}
}

// TestAccOwnership_AdoptOnlyOverATaintedRow runs both replacement orders on the
// CLI. With create_before_destroy, the create can't know that the row Terraform
// deletes afterwards has the same cluster.
func TestAccOwnership_AdoptOnlyOverATaintedRow(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH to run it on the CLI")
	}
	// The plugin server logs every request to stderr otherwise.
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for order, createFirst := range map[string]bool{"destroy first": false, "create first": true} {
		for name, skip := range skippingRefresh {
			for _, proof := range []ownership.Proof{ownership.TokenProof, ownership.NoProof} {
				for guard, guarded := range map[string]bool{"": false, ", under the provider's own": true} {
					n++
					cell := ownership.Cell{Kind: ownership.Kinds()[0], Row: ownership.TaintedRow, Live: ownership.Ready, Proof: proof, Command: ownership.AdoptOnly}
					project := n
					t.Run(fmt.Sprintf("%s, %s, %s%s", order, name, proof, guard), func(t *testing.T) {
						t.Parallel()
						w := newOwnedWorld(t, cell, project, api)
						w.seed()
						w.cli, w.createFirst, w.skipRefresh, w.adoptOnly = cli, createFirst, skip, guarded
						adoptsATaintedRowOnTheCLI(t, w)
					})
				}
			}
		}
	}
}

func adoptsATaintedRowOnTheCLI(t *testing.T, w *ownedWorld) {
	t.Helper()
	uid := w.uid
	done := w.onTheCLI().apply(t.Context(), w.row)
	if got := w.sent(); got != "" {
		t.Errorf("sent %q", got)
	}
	w.keeps(uid)
	if w.createFirst && w.cell.Proof == ownership.NoProof {
		want := fmt.Sprintf("adopt_uid = %q", uid)
		if w.adoptOnly {
			want = "Adopt-only cannot delete a resource" // The provider rejects the delete first.
		}
		containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), want)
		return
	}
	if done.failed() {
		t.Fatalf("failed with %q %q", done.planErrs, done.applyErrs)
	}
	w.row = done.row
	w.holds(uid)
}

// TestAccOwnership_AdoptOnlyWithAnotherID runs what TestOwnershipAdoptOnly_RefusesAnotherID
// does on the CLI, with both replacement orders. With create_before_destroy the
// row's cluster is deleted last, without the plan's private data.
func TestAccOwnership_AdoptOnlyWithAnotherID(t *testing.T) {
	cli := cliUnderTest(t)
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	commands := map[string]func(*ownedWorld){
		"apply":                refusesAnotherAndRecovers,
		"a saved destroy plan": func(w *ownedWorld) { w.tornDown(w.onTheCLI().destroy(w.t.Context(), w.row)) },
		"destroy":              func(w *ownedWorld) { w.tornDown(w.onTheCLI().destroyNow(w.t.Context(), w.row)) },
	}
	n := 0
	for _, row := range []ownership.Row{ownership.ReadyRow, ownership.TaintedRow} {
		for order, createFirst := range map[string]bool{"destroy first": false, "create first": true} {
			for name, skip := range skippingRefresh {
				for command, run := range commands {
					n++
					cell := ownership.Cell{Kind: ownership.Kinds()[0], Row: row, Live: ownership.Ready, Proof: ownership.TokenProof, Command: ownership.AdoptOnly}
					project := n
					t.Run(fmt.Sprintf("%s, %s, %s, %s", row, order, name, command), func(t *testing.T) {
						t.Parallel()
						w := newOwnedWorld(t, cell, project, api)
						w.seed()
						w.cli, w.createFirst, w.skipRefresh = cli, createFirst, skip
						w.namesAnother()
						run(w)
					})
				}
			}
		}
	}
}

// refusesAnotherAndRecovers follows the recovery instructions in the error. It
// restores `id`, adds `adopt_uid`, and runs a destroy.
func refusesAnotherAndRecovers(w *ownedWorld) {
	w.t.Helper()
	uid, c := w.uid, w.onTheCLI()
	done := c.apply(w.t.Context(), w.row)
	w.refusesAnother(done, w.row)
	if done.row != nil && done.row.tainted {
		// Terraform still replaces it, and create_before_destroy needs the proof.
		containsAll(w.t, "the state", rowText(w.t, done.row, "uid"), uid)
	}
	w.set(map[string]any{"id": w.id, createTokenAttribute: nil, adoptUIDAttribute: uid})
	c.configure()
	done = c.next(w.t.Context())
	if got := w.sent(); done.failed() || got != "" || done.deposed != nil {
		w.t.Fatalf("the apply after the refusal sent %q and ended with %+v", got, done)
	}
	w.row = done.row
	w.holds(uid)
	w.tornDown(c.next(w.t.Context(), "-destroy"))
}

// TestOwnershipAdoptOnly_DeletesNextToACreate checks that only a delete
// replanned during apply can follow an `adopt_only` create in a
// create_before_destroy replacement. Terraform plans other
// deletes before apply.
func TestOwnershipAdoptOnly_DeletesNextToACreate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ another, duringTheApply, goesOut bool }{
		"the row of another id, planned in the apply": {another: true, duringTheApply: true},
		"another resource, planned before the apply":  {another: true, goesOut: true},
		"the row of the same id":                      {duringTheApply: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.TaintedRow, ownership.Ready, ownership.TokenProof)
			uid := w.uid
			w.set(map[string]any{adoptOnlyAttribute: true})
			if tc.another {
				w.namesAnother()
			}
			c, out := w.core(), coreRun{row: w.row}
			walk := c.start()
			planner := walk
			if !tc.duringTheApply {
				planner = c.start()
			}
			private := c.planDelete(planner, w.row, &out)
			null := tftypes.NewValue(walk.obj, nil)
			if made := walk.apply(t.Context(), null, walk.plan(null, nil)); len(diagnosticErrors(made.diags)) != 0 {
				t.Fatalf("the `adopt_only` create failed: %s", protoDiagText(made.diags))
			}
			c.remove(t.Context(), walk, private, &out)
			if tc.goesOut {
				if out.failed() || w.liveUID() != "" {
					t.Errorf("the delete of another resource ended with %+v", out)
				}
				return
			}
			w.keeps(uid)
			if got := w.sent(); got != "" {
				t.Errorf("sent %q", got)
			}
			if tc.another {
				containsAll(t, "the refusal", strings.Join(out.applyErrs, "\n"), "was not deleted", w.id, adoptLine(uid), "nothing is created or deleted")
			} else if out.failed() || out.row != nil {
				t.Errorf("the old row of the same cluster ended with %+v", out)
			}
		})
	}
}

// A refresh doesn't know what the apply is for, so its warning over an
// unfinished create that's being deleted has to be true for every apply.
func TestAnAdoptOnlyApplyOverADeleteIsNotToldThatItFails(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.UnfinishedRow, ownership.Deleting, ownership.TokenProof)
	const fails = "fails without a write"
	plain := w.step()
	if len(plain.applyErrs) == 0 || w.sent() != "" {
		t.Fatalf("the plain apply sent %q and says %q", w.sent(), plain.applyErrs)
	}
	containsAll(t, "the plan of a plain apply", strings.Join(plain.planWarns, "\n"), createTeardownSummary, fails, "finish the create or change")
	w.set(map[string]any{adoptOnlyAttribute: true})
	done := w.step()
	if done.failed() || w.sent() != "" {
		t.Fatalf("the adopt_only apply sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	said := strings.Join(append(done.planWarns, done.applyWarn...), "\n")
	containsAll(t, "the adopt_only apply", said, createTeardownSummary)
	if strings.Contains(said, "An apply "+fails) {
		t.Errorf("an apply that works is told that it fails: %s", said)
	}
}

// TestAccOwnership_AdoptOnlyKeepsTheOldCluster starts with a tainted row and a
// configuration that identifies a different cluster the test owns. The apply
// records the second cluster and refuses to delete the first. The next apply
// can't determine why the old row remains, so the error warns about deletion
// and lists the steps to keep the first cluster.
func TestAccOwnership_AdoptOnlyKeepsTheOldCluster(t *testing.T) {
	cli := cliUnderTest(t)
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, tc := range []struct {
		name string
		then func(w *ownedWorld, c terraformCLI, old string)
	}{
		{"the steps of the refusal", func(w *ownedWorld, c terraformCLI, old string) {
			c.forgetsTheRows()
			w.set(map[string]any{"id": w.id, adoptUIDAttribute: old})
			c.configure()
			done := c.next(w.t.Context())
			if done.failed() || done.deposed != nil || w.sent() != "" {
				w.t.Fatalf("the apply after the steps sent %q and ended with %+v", w.sent(), done)
			}
			w.row = done.row
			w.holds(old)
			w.tornDown(c.next(w.t.Context(), "-destroy"))
		}},
		{"another apply", func(w *ownedWorld, c terraformCLI, _ string) {
			done := c.next(w.t.Context())
			if done.failed() || done.action != coreDelete || done.deposed != nil || w.sent() != coreDelete || w.liveUID() != "" {
				w.t.Errorf("want the delete that the refusal announced, sent %q: %+v", w.sent(), done)
			}
		}},
		{"a destroy", func(w *ownedWorld, c terraformCLI, _ string) {
			done := c.next(w.t.Context(), "-destroy")
			if done.failed() || done.row != nil || done.deposed != nil || w.sent() != "delete, delete" {
				w.t.Errorf("the destroy sent %q and ended with %+v", w.sent(), done)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newOwnedWorld(t, ownership.Cell{
				Kind: ownership.Kinds()[0], Row: ownership.TaintedRow, Live: ownership.Ready, Proof: ownership.TokenProof, Command: ownership.AdoptOnly,
			}, n+1, api)
			w.seed()
			old := w.uid
			w.cli, w.createFirst = cli, true
			w.namesAnother()
			other := w.kind.collection + "/" + w.id + "-other"
			w.p.must(http.MethodPost, w.kind.collection, map[string]any{
				"id": w.id + "-other", "clusterType": w.kind.config["cluster_type"], "tags": map[string]any{createTokenTag(): ownedToken},
			})
			w.p.await(other, settledState)
			c := w.onTheCLI()
			done := c.apply(t.Context(), w.row)
			if len(done.applyErrs) == 0 || w.sent() != "" || done.deposed == nil || w.boundTo(done.deposed) != old || w.boundTo(done.row) == "" {
				t.Fatalf("setup: want the other cluster recorded and the old one kept, sent %q: %+v", w.sent(), done)
			}
			containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"),
				fmt.Sprintf("The next apply deletes cluster %q with the UID %s", w.id, old), "Put `id`, `region` and `project` back", "terraform state rm", adoptLine(old))
			tc.then(w, c, old)
		})
	}
}

// forgetsTheRows runs `terraform state rm`, which also
// removes the deposed row.
func (c terraformCLI) forgetsTheRows() {
	c.w.t.Helper()
	cmd := exec.CommandContext(c.w.t.Context(), c.w.cli, "state", "rm", ResourceName(c.w.kind.suffix)+".it")
	cmd.Dir = c.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		c.w.t.Fatalf("state rm: %v\n%s", err, out)
	}
}
