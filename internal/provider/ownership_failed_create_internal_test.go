package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// The ownership table covers a single command after a failed create. These
// tests cover sequences of commands and plans that wait.

// provenKinds are the kinds that can prove a failed create, each with a
// configuration that its next create needs.
func provenKinds() map[string]ownership.Cell {
	out := map[string]ownership.Cell{}
	for _, kind := range ownership.Kinds() {
		if kind.FailedCreate == "" {
			continue
		}
		for _, proof := range []ownership.Proof{ownership.DerivedProof, ownership.TokenProof, ownership.NoProof} {
			cell := ownership.Cell{
				Kind: kind, Row: ownership.UnfinishedRow, Live: ownership.FailedCreate, Proof: proof, Command: ownership.Apply,
			}
			if cell.Impossible() == "" {
				out[kind.Name] = cell
				break
			}
		}
	}
	return out
}

// failedCreateCase runs on the model of Terraform and on the CLI.
type failedCreateCase struct {
	name string
	// kinds is nil for all that prove a failed create.
	kinds []string
	run   func(w *ownedWorld)
}

func failedCreateCases() []failedCreateCase {
	return []failedCreateCase{
		{name: "the next apply replaces it", run: replacesTheFailedCreate},
		{name: "its end was recorded again", kinds: []string{ownership.Cluster}, run: func(w *ownedWorld) {
			recordsTheEndAgain(w)
			replacesTheFailedCreate(w)
		}},
		{name: "destroyed after its end was recorded again", kinds: []string{ownership.Cluster}, run: func(w *ownedWorld) {
			recordsTheEndAgain(w)
			w.cell.Command = ownership.Destroy
			if done := w.step(); done.failed() || done.row != nil || w.sent() != "delete" {
				w.t.Errorf("the destroy left a row (%t) or sent %q: %q %q", done.row != nil, w.sent(), done.planErrs, done.applyErrs)
			}
		}},
		{name: "it came back after the plan", run: sparesARepairedObject},
		{name: "it failed again after the plan", kinds: []string{ownership.InstanceGroup, ownership.Subnet}, run: sparesALaterFailure},
		{name: "destroyed after it came back", run: destroysARepairedObject},
		{name: "destroyed without a refresh after it came back", run: func(w *ownedWorld) {
			w.skipRefresh = true
			destroysARepairedObject(w)
		}},
		{name: "somebody replaced it after the plan", run: sparesAnotherObject},
		{name: "imported", kinds: []string{ownership.Cluster, ownership.FileStore, ownership.Subnet}, run: replacesAnImportedFailure},
		{name: "imported without proof", kinds: []string{ownership.InstanceGroup}, run: keepsAnImportedFailure},
		{name: "created first", run: replacesInTheOtherOrder},
	}
}

func eachFailedCreate(t *testing.T, api *fake.Transport, cli string) {
	t.Helper()
	cells, n := provenKinds(), 0
	for _, c := range failedCreateCases() {
		for _, kind := range ownership.Kinds() {
			cell, proven := cells[kind.Name]
			if !proven || c.kinds != nil && !slices.Contains(c.kinds, kind.Name) {
				continue
			}
			n++
			at := n
			t.Run(c.name+"/"+kind.Name, func(t *testing.T) {
				t.Parallel()
				w := newOwnedWorld(t, cell, at, api)
				w.seed()
				w.cli = cli
				c.run(w)
			})
		}
	}
}

func TestOwnershipGroup_FailedCreate(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	eachFailedCreate(t, api, "")
}

// TestAccOwnership_FailedCreate is the same on the CLI, which plans a
// replacement twice and passes its private data on.
func TestAccOwnership_FailedCreate(t *testing.T) {
	cli, api := onEachCLI(t)
	eachFailedCreate(t, api, cli)
}

// step runs the next normal apply using the model or CLI
// selected for the test.
func (w *ownedWorld) step() coreRun {
	w.t.Helper()
	w.p.forget()
	done := w.run()
	w.row = done.row
	return done
}

func (w *ownedWorld) hasNothingToDo() {
	w.t.Helper()
	done := w.step()
	if done.failed() || done.action != coreNoOp || w.sent() != "" {
		w.t.Fatalf("one more apply plans %q and sends %q: %q %q", done.action, w.sent(), done.planErrs, done.applyErrs)
	}
}

func replacesTheFailedCreate(w *ownedWorld) {
	w.t.Helper()
	failed, name := w.uid, rowText(w.t, w.row, "id")
	done := w.step()
	if done.failed() || w.sent() != "delete, create" {
		w.t.Fatalf("the apply sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	containsAll(w.t, "the plan's warnings", strings.Join(done.planWarns, "\n"), "after its create failed", failed)
	if got := rowText(w.t, w.row, "id"); got != name {
		w.t.Errorf("the new object is %q, want the name of the failed one, %q", got, name)
	}
	if got := w.boundTo(w.row); got == failed || got != w.liveUID() {
		w.t.Errorf("the row holds %q, the platform %q, the failed one was %q", got, w.liveUID(), failed)
	}
	w.hasNothingToDo()
}

// refusesARepairedObject applies a saved plan to an object that works by then.
func refusesARepairedObject(w *ownedWorld) {
	w.t.Helper()
	uid := w.uid
	w.between = w.comesBack
	w.keepsAfterARefusal(w.step(), uid)
	w.between = nil
}

func sparesARepairedObject(w *ownedWorld) {
	w.t.Helper()
	uid := w.uid
	refusesARepairedObject(w)
	if done := w.step(); done.failed() || w.sent() != "" {
		w.t.Errorf("the next apply sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(uid)
}

// sparesALaterFailure applies a saved plan after the object recovered and then
// failed during a different operation, such as deletion.
func sparesALaterFailure(w *ownedWorld) {
	w.t.Helper()
	uid := w.uid
	w.between = func() {
		w.p.showAs(uid, func(o map[string]any) {
			switch w.cell.Kind.Name {
			case ownership.InstanceGroup:
				o["executionId"] = "a-later-execution"
			case ownership.Subnet:
				o["cidr"] = "10.9.8.0/24"
			}
		})
	}
	done := w.step()
	w.keepsAfterARefusal(done, uid)
	containsAll(w.t, "the error", strings.Join(done.applyErrs, "\n"), "Nothing was deleted", "Plan again")
	w.between = nil
	if done = w.step(); done.action == coreReplace || w.sent() != "" {
		w.t.Errorf("the next apply plans %q and sends %q: %q %q", done.action, w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(uid)
}

// comesBack simulates the platform completing creation after initially
// reporting a failure.
func (w *ownedWorld) comesBack() {
	w.p.showAs(w.uid, func(o map[string]any) {
		if o["state"] != failedState {
			return // A later delete shows.
		}
		o["state"] = settledState
		delete(o, "stateReason")
		delete(o, "stateMessage")
		delete(o, "statusReason")
		delete(o, "reconciling")
		if op, runs := o["operation"].(map[string]any); runs {
			op["status"] = string(k0rdent.OperationStatusSucceeded)
		}
		if w.cell.Kind.Name == ownership.Subnet {
			o["cidr"] = "10.9.8.0/24"
		}
	})
}

// destroysARepairedObject runs `terraform destroy` immediately after the
// refusal. The row still has the replacement marker, but the new command
// requests a destroy.
func destroysARepairedObject(w *ownedWorld) {
	w.t.Helper()
	skip := w.skipRefresh
	w.skipRefresh = false
	refusesARepairedObject(w)
	marked := strings.Contains(string(w.row.private), fmt.Sprintf("%q", replacesFailedKey.name))
	// A cluster's delete compares the recorded failure instead.
	if !marked && w.cell.Kind.Name != ownership.Cluster {
		w.t.Fatalf("setup: the row has no mark, so nothing here can trip over it: %s", w.row.private)
	}
	w.skipRefresh = skip
	w.cell.Command = ownership.Destroy
	if done := w.step(); done.failed() || done.row != nil || w.sent() != "delete" {
		w.t.Errorf("the destroy left a row (%t) or sent %q: %q %q", done.row != nil, w.sent(), done.planErrs, done.applyErrs)
	}
}

func (w *ownedWorld) keepsAfterARefusal(done coreRun, uid string) {
	w.t.Helper()
	if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || w.sent() != "" {
		w.t.Fatalf("want a plan and an apply that fails and sends nothing, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(uid)
	if w.row == nil || w.row.tainted {
		w.t.Fatalf("the refused apply left the row %+v", w.row)
	}
}

// sparesAnotherObject applies a saved plan after somebody else deleted the
// failed object and made another under its name.
func sparesAnotherObject(w *ownedWorld) {
	w.t.Helper()
	other := ""
	w.between = func() {
		w.p.must(http.MethodDelete, w.path(), nil)
		w.p.await(w.path(), "")
		w.p.must(http.MethodPost, w.p.posted.path, w.p.posted.body)
		w.p.await(w.path(), settledState)
		other = w.liveUID()
	}
	done := w.step()
	if len(done.planErrs) > 0 || strings.Contains(w.sent(), "delete") {
		w.t.Fatalf("sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	if other == w.uid {
		w.t.Fatal("setup: the object is still the same")
	}
	w.keeps(other)
}

// imported is the row that `terraform import` and its refresh leave.
func (w *ownedWorld) imported() *coreRow {
	w.t.Helper()
	id := w.row.scoped(w.t)
	run := w.core().start()
	resp, err := run.ps.ImportResourceState(w.t.Context(), &tfprotov6.ImportResourceStateRequest{TypeName: run.typeName, ID: id})
	if err != nil {
		w.t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 || len(resp.ImportedResources) != 1 {
		w.t.Fatalf("the import of %s left %d rows: %q", id, len(resp.ImportedResources), errs)
	}
	got := resp.ImportedResources[0]
	var out coreRun
	row := w.core().refresh(run, &coreRow{value: run.value(got.State), private: got.Private}, &out)
	if out.failed() || row == nil {
		w.t.Fatalf("the read of the import left %v: %q", row, out.planErrs)
	}
	return row
}

// scoped is the ID that imports the row's object.
func (r *coreRow) scoped(t *testing.T) string {
	t.Helper()
	parts := []string{formalRegion, rowText(t, r, nameProject)}
	if parent := rowText(t, r, "network"); parent != "" {
		parts = append(parts, parent)
	}
	return strings.Join(append(parts, rowText(t, r, "id")), "/")
}

func replacesAnImportedFailure(w *ownedWorld) {
	w.t.Helper()
	w.row = w.imported()
	replacesTheFailedCreate(w)
}

// keepsAnImportedFailure covers a resource type whose only evidence of a
// failed create was in the original row. Import doesn't restore that evidence.
// The ownership table lists the expected exit code.
func keepsAnImportedFailure(w *ownedWorld) {
	w.t.Helper()
	uid := w.uid
	w.row = w.imported()
	if done := w.step(); done.action == coreReplace || w.sent() != "" {
		w.t.Errorf("the apply plans %q and sends %q", done.action, w.sent())
	}
	w.keeps(uid)
}

// replacesInTheOtherOrder checks that `create_before_destroy` fails while the
// failed object occupies the requested name. It then verifies that deleting
// the object first allows replacement.
func replacesInTheOtherOrder(w *ownedWorld) {
	w.t.Helper()
	if w.cli == "" {
		w.t.Skip("only the CLI knows the order")
	}
	uid := w.uid
	w.createFirst = true
	for range 2 {
		done := w.step()
		if len(done.applyErrs) == 0 || w.sent() != "" {
			w.t.Fatalf("want an apply that fails and sends nothing, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
		}
		if w.cell.Kind.TakesToken() {
			containsAll(w.t, "the apply", strings.Join(done.applyErrs, "\n"), "create_before_destroy")
		}
		w.keeps(uid)
	}
	w.createFirst = false
	if done := w.step(); done.failed() || w.sent() != "delete, create" {
		w.t.Fatalf("the apply in the other order sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.hasNothingToDo()
}

// A plan can be made twice in one run, and the time in which a failure may
// still clear could end between the two. So the refresh decides, once.
func TestThePlanOfAFailingCreateDoesNotLookAtTheClock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		refresh, planned time.Duration
		want             string
	}{
		{"the time ends after the refresh", time.Hour, time.Nanosecond, coreUpdate},
		{"the time was over at the refresh", time.Nanosecond, time.Hour, coreReplace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.UnfinishedRow, ownership.FailingCreate, ownership.TokenProof)
			var out coreRun
			w.window = tc.refresh
			row := w.core().refresh(w.core().start(), w.row, &out)
			w.window = tc.planned
			planned, ok := w.core().plan(w.core().start(), row, &out)
			if !ok || planned.action != tc.want {
				t.Errorf("the plan is %q, want %q: %q", planned.action, tc.want, out.planErrs)
			}
		})
	}
}

// recordsTheEndAgain saves the failure in the row. Then the platform records a
// later end of the same create, as it does when a run that its watchdog gave up
// on really ends.
func recordsTheEndAgain(w *ownedWorld) {
	w.t.Helper()
	done := w.core().refreshOnly(w.row)
	if done.failed() {
		w.t.Fatalf("setup: the refresh failed: %q", done.planErrs)
	}
	w.row = done.row
	if err := checkHeldCreateRecord(w.row.private, "failed", w.uid); err != nil {
		w.t.Fatalf("setup: the refresh saved no proof: %v", err)
	}
	w.p.showAs(w.uid, func(o map[string]any) {
		if operation, has := o["operation"].(map[string]any); has {
			movesTheEnd(w.t, operation, time.Microsecond)
		}
	})
}

func movesTheEnd(t *testing.T, operation map[string]any, by time.Duration) {
	t.Helper()
	text, ended := operation["completedAt"].(string)
	if !ended {
		return // A later operation runs.
	}
	completed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Errorf("the operation has no usable end: %v", operation)
	}
	operation["completedAt"] = completed.Add(by).Format(time.RFC3339Nano)
}

// TestAnotherFailureOfTheSameClusterIsNotReplaced checks that another
// execution, another outcome or an earlier end isn't taken for the create
// failure in the row. The cluster may have served workloads before it failed
// that way.
func TestAnotherFailureOfTheSameClusterIsNotReplaced(t *testing.T) {
	t.Parallel()
	const cancelledLater = "the same execution ended again, cancelled"
	for _, tc := range []struct {
		name string
		// recorded has the proof in the row before the operation changes. An
		// import has none, so its refresh asks for the stages of a create.
		recorded bool
		change   func(t *testing.T, object, operation map[string]any)
	}{
		{"the same execution ended earlier", true, func(t *testing.T, _, operation map[string]any) {
			t.Helper()
			movesTheEnd(t, operation, -time.Microsecond)
		}},
		{"the same execution was cancelled", true, func(_ *testing.T, _, operation map[string]any) {
			operation["status"] = string(k0rdent.OperationStatusCancelled)
		}},
		{cancelledLater, true, func(t *testing.T, object, operation map[string]any) {
			t.Helper()
			object["stateReason"] = string(k0rdent.StateReasonCANCELLED)
			operation["status"] = string(k0rdent.OperationStatusCancelled)
			movesTheEnd(t, operation, time.Microsecond)
		}},
		{"the stages are of another execution", false, func(_ *testing.T, _, operation map[string]any) {
			if _, staged := operation["stages"]; staged {
				operation["executionId"] = "another-execution"
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.UnfinishedRow, ownership.FailedCreate, ownership.TokenProof)
			if tc.recorded {
				var out coreRun
				w.row = w.core().refresh(w.core().start(), w.row, &out)
				if err := checkHeldCreateRecord(w.row.private, "failed", w.uid); err != nil || out.failed() {
					t.Fatalf("setup: the refresh saved no proof: %v %q", err, out.planErrs)
				}
			}
			w.p.showAs(w.uid, func(o map[string]any) {
				if operation, has := o["operation"].(map[string]any); has {
					tc.change(t, o, operation)
				}
			})
			if !tc.recorded {
				w.row = w.imported()
			}
			done := w.step()
			// A cancelled operation is final, so its apply has nothing to wait for.
			fails := tc.name != cancelledLater
			if done.action == coreReplace || w.sent() != "" || fails != (len(done.applyErrs) > 0) {
				t.Errorf("want an apply that sends nothing and fails (%t), it plans %q and sends %q: %q %q", fails, done.action, w.sent(), done.planErrs, done.applyErrs)
			}
			w.keeps(w.uid)
		})
	}
}

// A failure after the object was ready isn't a failed create, whatever the row
// still says about its create.
func TestALaterFailureIsNotReplaced(t *testing.T) {
	t.Parallel()
	// The API may report the create execution again after the group becomes
	// ready. The provider clears the recorded execution at readiness to avoid
	// misclassifying a later failure.
	failsAgain := func(w *ownedWorld, made groupCreate) {
		w.p.showAs(w.uid, func(o map[string]any) {
			if o["state"] == settledState {
				o["state"], o["stateReason"], o["executionId"] = failedState, "INTERNAL", made.Execution
			}
		})
	}
	for _, tc := range []struct {
		name, kind string
		live       ownership.Live
		proof      ownership.Proof
		then       func(w *ownedWorld, made groupCreate)
	}{
		{"a change failed", ownership.Cluster, ownership.FailedLater, ownership.TokenProof, nil},
		{"a change failed", ownership.InstanceGroup, ownership.FailedLater, ownership.NoProof, nil},
		{"a change failed", ownership.Subnet, ownership.FailedLater, ownership.TokenProof, nil},
		{"an apply saw it ready", ownership.InstanceGroup, ownership.Creating, ownership.NoProof, func(w *ownedWorld, made groupCreate) {
			if done := w.step(); done.failed() || done.action != coreUpdate || rowText(w.t, w.row, nameState) != settledState {
				w.t.Fatalf("setup: the apply that plans %q didn't finish the create: %q %q", done.action, done.planErrs, done.applyErrs)
			}
			failsAgain(w, made)
		}},
		{"a refresh saw it ready", ownership.InstanceGroup, ownership.Ready, ownership.NoProof, func(w *ownedWorld, made groupCreate) {
			done := w.core().refreshOnly(w.row)
			if done.failed() || rowText(w.t, done.row, nameState) != settledState {
				w.t.Fatalf("setup: the refresh didn't see it ready: %q", done.planErrs)
			}
			w.row = done.row
			failsAgain(w, made)
		}},
	} {
		t.Run(tc.name+"/"+tc.kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, tc.kind, ownership.UnfinishedRow, tc.live, tc.proof)
			if tc.then != nil {
				tc.then(w, unfinishedGroupCreate(w))
			}
			done := w.step()
			if done.action == coreReplace || w.sent() != "" {
				t.Errorf("the apply plans %q and sends %q: %q", done.action, w.sent(), done.planWarns)
			}
			if got := rowText(t, w.row, nameState); got != failedState {
				t.Errorf("the row is %q, so nothing here showed a failure", got)
			}
			w.keeps(w.uid)
		})
	}
}

// unfinishedGroupCreate is what the row recorded about the group's create.
func unfinishedGroupCreate(w *ownedWorld) (made groupCreate) {
	w.t.Helper()
	keys, err := rawPrivate(w.row.private).decode()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := json.Unmarshal(keys[groupCreateKey.name], &made); err != nil || made.Execution == "" {
		w.t.Fatalf("setup: the row has no execution of its create: %v %s", err, w.row.private)
	}
	return made
}

// A security group that was ready since its unfinished create can be repaired
// when it fails again.
func TestASecurityGroupThatCameBackIsRepairedAgain(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.SecurityGroup, ownership.UnfinishedRow, ownership.Ready, ownership.TokenProof)
	fails := func() { w.p.showAs(w.uid, func(o map[string]any) { o["state"] = failedState }) }
	refresh := func(want string) {
		done := w.core().refreshOnly(w.row)
		if done.failed() || rowText(t, done.row, nameState) != want {
			t.Fatalf("setup: the refresh didn't see it %s: %q", want, done.planErrs)
		}
		w.row = done.row
	}
	fails()
	refresh(failedState)
	w.p.showTheTruth()
	refresh(settledState)
	fails()
	if done := w.step(); done.failed() || w.sent() != "update" {
		t.Errorf("the repair sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(w.uid)
}

// TestAnApplyFailsWithTheCreateItWaitsFor checks that apply fails if the
// create it resumes fails, unless `on_failed = "keep"` allows it to record the
// cluster unchanged.
func TestAnApplyFailsWithTheCreateItWaitsFor(t *testing.T) {
	t.Parallel()
	fails := func(w *ownedWorld) {
		ended := time.Now().UTC().Format(time.RFC3339Nano)
		w.p.showAs(w.uid, func(o map[string]any) {
			o["state"], o["stateReason"], o["stateMessage"] = failedState, "INTERNAL", "the platform lost it"
			if operation, has := o["operation"].(map[string]any); has {
				operation["status"], operation["completedAt"] = string(k0rdent.OperationStatusFailed), ended
			}
		})
	}
	for _, tc := range []struct {
		name string
		ends func(w *ownedWorld)
	}{{"failed", fails}, {"cancelled", (*ownedWorld).cancelCreate}} {
		for _, kept := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/kept=%t", tc.name, kept), func(t *testing.T) {
				t.Parallel()
				w := start(t, ownership.Cluster, ownership.UnfinishedRow, ownership.Creating, ownership.TokenProof)
				if kept {
					w.config = w.with(map[string]any{"id": w.id, createTokenAttribute: ownedToken, onFailedAttribute: failedKept})
				}
				w.between = func() { tc.ends(w) }
				done := w.step()
				if done.action != coreUpdate || len(done.planErrs) > 0 || w.sent() != "" {
					t.Fatalf("setup: the apply plans %q and sends %q: %q", done.action, w.sent(), done.planErrs)
				}
				if failed := len(done.applyErrs) > 0; failed == kept {
					t.Errorf("the apply over a create that %s ended with %q %q", tc.name, done.applyErrs, done.applyWarn)
				}
				if got := rowText(t, w.row, nameState); got != failedState || w.row.tainted {
					t.Errorf("the row is %q, tainted %t, want the failed cluster", got, w.row.tainted)
				}
				w.keeps(w.uid)
			})
		}
	}
}
