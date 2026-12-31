package provider

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestLocalDeleteWaitStopsAtTheCreateDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const limit = 10 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		begin := time.Now()
		create := convergingCreate{lookup: func(context.Context, string) createLookup {
			t.Error("read the object before the delete ended")
			return createLookup{}
		}}
		if fate := create.awaitLocalDelete(ctx, begin, &reservedDeletes{ended: make(chan struct{})}); fate != deleteUnfinished {
			t.Fatal("retried while the delete was still pending")
		}
		if elapsed := time.Since(begin); elapsed != limit || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("wait ended after %v with %v, want the operation deadline", elapsed, ctx.Err())
		}
	})
}

func TestCreateContinuesAfterTheDeleteKeepsTheObject(t *testing.T) {
	t.Parallel()
	for _, finishDuringLookup := range []bool{false, true} {
		name := "while waiting"
		if finishDuringLookup {
			name = "during lookup"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testCreateBesideKeptDelete(t, finishDuringLookup)
			})
		})
	}
}

func testCreateBesideKeptDelete(t *testing.T, finishDuringLookup bool) {
	t.Helper()
	const id, uid = "shared", "shared-uid"
	var marks takeovers
	held := deletedObject{uid: uid}
	done, fate := marks.startDelete(held, "", nil)
	if fate != goesOut {
		t.Fatalf("could not reserve the old UID: %v", fate)
	}
	looks := marks.lookForUID(uid)
	ctx, cancel := context.WithTimeout(withSearch(t.Context(), looks), time.Second)
	defer cancel()
	if !finishDuringLookup {
		go func() {
			select {
			case <-looks.ended:
			case <-ctx.Done():
			}
			done(leavesObject)
		}()
	}
	reads := 0
	create := convergingCreate{
		key:  createKey{id: id, token: "token", durableToken: true, hasTags: true},
		kind: "thing", lookupBeforeSend: true,
		lookup: func(context.Context, string) createLookup {
			reads++
			if reads == 1 && finishDuringLookup {
				done(leavesObject)
			}
			return createLookup{found: true, uid: uid, token: "token", state: settledState}
		},
	}
	private := memPrivate{}
	outcome, made, diags := create.runReserved(ctx, createRecording{private: private, taken: &marks},
		func(createdAs) bool { return true }, nil)
	if outcome != createDone || !made.reserved || made.uid != uid || reads != 1 || diags.HasError() {
		t.Fatalf("the kept UID wasn't taken over after one read: outcome %v, UID %q, reads %d, diagnostics %v", outcome, made.uid, reads, diags)
	}
}

type createBesideDeleteCase struct {
	next       createLookup
	cancel     bool
	ended      bool
	kept       bool
	unfinished bool
	delay      time.Duration
}

func TestCreateWaitsForTheOldUIDToBeDeleted(t *testing.T) {
	t.Parallel()
	const id, oldUID = "shifted", "old-uid"
	for name, tc := range map[string]createBesideDeleteCase{
		"gone":               {},
		"gone during lookup": {ended: true},
		"slow delete":        {delay: 3 * time.Second},
		"not confirmed":      {unfinished: true, next: createLookup{found: true, uid: oldUID}},
		"old UID reappears":  {next: createLookup{found: true, uid: oldUID, token: "token"}},
		"gone beside kept":   {next: createLookup{found: true, uid: oldUID, token: "token"}, kept: true},
		"reused ID":          {next: createLookup{found: true, uid: "foreign-uid"}},
		"unreadable":         {next: createLookup{err: context.DeadlineExceeded}},
		"cancelled":          {next: createLookup{found: true, uid: oldUID}, cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testCreateBesideReservedDelete(t, id, oldUID, tc)
			})
		})
	}
}

func testCreateBesideReservedDelete(t *testing.T, id, oldUID string, tc createBesideDeleteCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var marks takeovers
	done, fate := marks.startDelete(deletedObject{uid: oldUID}, "", nil)
	if fate != goesOut {
		t.Fatalf("could not reserve the old UID for deletion: %v", fate)
	}
	release := func() { done(goesOut) }
	if tc.unfinished {
		release = func() { done(deleteUnfinished) }
	}
	if tc.kept {
		keep, fate := marks.startDelete(deletedObject{uid: oldUID}, "", nil)
		if fate != goesOut {
			t.Fatalf("could not reserve the second row for deletion: %v", fate)
		}
		release = func() {
			done(goesOut)
			keep(leavesObject)
		}
	}
	looks := marks.lookForUID(oldUID)
	finished := make(chan struct{})
	staleRead := make(chan struct{})
	go func() {
		defer close(finished)
		defer release()
		select {
		case <-looks.ended:
			if tc.delay > 0 {
				<-time.After(tc.delay)
			}
			if tc.cancel {
				cancel()
			}
		case <-staleRead:
		case <-ctx.Done():
		}
	}()
	defer func() {
		cancel()
		<-finished
	}()
	plan := finishPlan(t)
	private := memPrivate{}
	recording := createRecording{
		plan:    plan,
		state:   &tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)},
		private: private,
		diags:   &diag.Diagnostics{},
		taken:   &marks,
	}
	sends := 0
	reads := 0
	create := convergingCreate{
		key:  createKey{id: id, token: "token", durableToken: true, hasTags: true},
		kind: "thing", lookupBeforeSend: true,
		importID: func(id string) string { return id },
		lookup: func(context.Context, string) createLookup {
			reads++
			if reads == 1 {
				if tc.ended {
					close(staleRead)
					<-finished
				}
				return createLookup{found: true, uid: oldUID, token: "token", state: settledState}
			}
			if marks.deletes(oldUID) {
				t.Error("looked again before the delete released the UID")
				return createLookup{found: true, uid: oldUID, token: "token", state: settledState}
			}
			if marks.underWay(deletedObject{uid: oldUID}) == nil {
				t.Error("the create didn't protect its lookup after the delete")
			}
			return tc.next
		},
		send: func(context.Context) createAnswer {
			sends++
			return answerCreated(id)
		},
	}
	finish := createFinish[finishModel]{
		claimWait: func(context.Context, createdAs) error {
			t.Error("waited for a takeover after the delete reserved the object")
			return errMissingProof
		},
		claimed: func(context.Context, createdAs) (finishModel, diag.Diagnostics, diag.Diagnostics) {
			t.Error("tried to take over the object after the delete reserved it")
			return finishModel{}, nil, nil
		},
		wait: func(context.Context, string) error { return nil },
		read: func(context.Context, string) (finishModel, bool, diag.Diagnostics) {
			return finishModel{ID: types.StringValue(id), State: types.StringValue(settledState), uid: createdUID}, true, nil
		},
	}
	_, ok := finish.run(withSearch(ctx, looks), create, recording)
	if tc.unfinished && reads != 1 || !tc.cancel && !tc.unfinished && reads != 2 {
		t.Errorf("got %d reads after delete, want one for an unconfirmed delete and two for a confirmed delete", reads)
	}
	if tc.next.absent() {
		if !ok || recording.diags.HasError() || sends != 1 || heldUID(ctx, private) != createdUID {
			t.Fatalf("did not create after the delete: sends %d, diagnostics %v", sends, *recording.diags)
		}
	} else if ok || !recording.diags.HasError() || sends != 0 || !recording.state.Raw.IsNull() {
		t.Fatalf("recorded state or sent a create without proof: sends %d, diagnostics %v", sends, *recording.diags)
	}
}
