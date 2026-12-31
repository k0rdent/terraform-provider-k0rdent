package provider

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// The run ends during the first read after an answer that leaves the create
// open. One more read decides, and only a proof gives the object to the create.
func TestStoppedCreateIsReadOnceMore(t *testing.T) {
	ours := createLookup{found: true, uid: "u", token: "t"}
	other := createLookup{found: true, uid: "x", token: "another"}
	const gateway = `{"message":"upstream timed out"}`
	for _, tc := range []struct {
		name   string
		answer createAnswer
		last   createLookup
		uid    string
		reads  int
	}{
		{"lost, ours", createAnswer{err: io.ErrUnexpectedEOF}, ours, "u", 2},
		{"lost, another's", createAnswer{err: io.ErrUnexpectedEOF}, other, "", 2},
		{"lost, absent", createAnswer{err: io.ErrUnexpectedEOF}, createLookup{}, "", 2},
		{"gateway timeout, ours", submissionAnswer(504, gateway), ours, "u", 2},
		{"gateway timeout, another's", submissionAnswer(504, gateway), other, "", 2},
		{"no identity, ours", submissionAnswer(201, `{}`), ours, "u", 2},
		{"conflict, ours", submissionAnswer(409, `{}`), ours, "u", 2},
		{"conflict, another's", submissionAnswer(409, `{}`), other, "", 2},
		{"refused", submissionAnswer(403, `{}`), ours, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			c, sends, reads := submissionCreate(tc.answer, createLookup{})
			c.lookup = func(ctx context.Context, _ string) createLookup {
				*reads++
				if *reads == 1 {
					stop()
					return createLookup{err: ctx.Err()}
				}
				return tc.last
			}
			outcome, made, ds := c.run(ctx)
			if *sends != 1 || *reads != tc.reads {
				t.Errorf("%d creates and %d reads, want 1 and %d", *sends, *reads, tc.reads)
			}
			if made.uid != tc.uid || (outcome == createDone) != (tc.uid != "") || made.lookUntil.IsZero() != (tc.uid == "") {
				t.Errorf("outcome %v made %+v, want UID %q", outcome, made, tc.uid)
			}
			if ds.HasError() == (tc.uid != "") {
				t.Errorf("wrong diagnostics for UID %q: %v", tc.uid, ds)
			}
		})
	}
}

// The first create may have landed and the run ends before the second one is
// sent. The error can't say that nothing was sent.
func TestStopBeforeTheSecondSendSaysTheFirstIsOpen(t *testing.T) {
	c, _, _ := submissionCreate(createAnswer{}, createLookup{})
	s := &createSubmission{c: *c, unanswered: io.ErrUnexpectedEOF}
	if _, ok := s.sdkRefusal(t.Context(), nil, createLookup{err: errors.New("read stopped")}, errors.New("read stopped")); !ok {
		t.Fatal("the create goes on")
	}
	if len(s.diags) != 1 || !strings.Contains(s.diags[0].Detail(), "couldn't send it again") {
		t.Errorf("diagnostics %v", s.diags)
	}
}

// An object that an earlier run can have made gets a row at a stop only if the
// next plan has no reason to replace it.
func TestStoppedCreateKeepsOnlyWhatTheNextPlanKeeps(t *testing.T) {
	stopped, stop := context.WithCancel(t.Context())
	stop()
	soon := time.Now().Add(time.Minute)
	for _, tc := range []struct {
		name            string
		ctx             context.Context
		until           time.Time
		keep            bool
		state           string
		differs, failed bool
		want            bool
	}{
		{name: "creating", ctx: stopped, until: soon, state: creatingState, want: true},
		{name: "active", ctx: stopped, until: soon, state: settledState, want: true},
		{name: "other settings", ctx: stopped, until: soon, state: settledState, differs: true},
		{name: "unreadable", ctx: stopped, until: soon, failed: true},
		{name: "failed", ctx: stopped, until: soon, state: failedState},
		{name: "deleting", ctx: stopped, until: soon, state: stateDeleting},
		{name: "found before the stop", ctx: stopped, state: settledState},
		{name: "timed out with keep", ctx: t.Context(), until: soon, keep: true, state: creatingState, want: true},
		{name: "timed out", ctx: t.Context(), until: soon, state: creatingState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := createFinish[networkModel]{claimed: func(ctx context.Context, _ createdAs) (networkModel, diag.Diagnostics, diag.Diagnostics) {
				if ctx.Err() != nil {
					t.Error("the stop also ended the comparison")
				}
				var differs, failed diag.Diagnostics
				if tc.differs {
					differs.AddError("Different", "Another setting.")
				}
				if tc.failed {
					failed.AddError("Unreadable", "The platform answered 500.")
				}
				return networkModel{settlement: createSettlement{name: tc.state}}, differs, failed
			}}
			made := createdAs{id: "n", uid: "u", claimed: true, lookUntil: tc.until}
			if got := made.keptAtStop(tc.ctx, tc.keep, f.matchesAtStop(made)); got != tc.want {
				t.Errorf("kept = %t, want %t", got, tc.want)
			}
		})
	}
}
