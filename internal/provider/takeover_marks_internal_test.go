package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// The delete of an old row ends as the takeover it waited for did.
func TestSettleFollowsTheTakeover(t *testing.T) {
	t.Parallel()
	const uid, old = "uid", ""
	for name, tc := range map[string]struct {
		saved []bool // One takeover each. All of them run at once.
		want  deleteFate
	}{
		"none under way":            {want: nothingTaken},
		"saved":                     {saved: []bool{true}, want: leavesObject},
		"failed":                    {saved: []bool{false}, want: takeoverFailed},
		"one saved, a later failed": {saved: []bool{true, false}, want: leavesObject},
		"one failed, a later saved": {saved: []bool{false, true}, want: leavesObject},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var marks takeovers
			for i := range tc.saved {
				if !marks.begin(uid, string(rune('a'+i))) {
					t.Fatal("the takeover didn't begin")
				}
			}
			fate := make(chan deleteFate, 1)
			go func() { fate <- marks.settle(t.Context(), deletedObject{uid: uid}, old) }()
			for i, saved := range tc.saved {
				select {
				case got := <-fate:
					t.Fatalf("settled as %d with takeover %d still under way", got, i)
				case <-time.After(10 * time.Millisecond):
				}
				marks.end(string(rune('a'+i)), saved)
			}
			if got := <-fate; got != tc.want {
				t.Errorf("settled as %d, want %d", got, tc.want)
			}
		})
	}
}

// A wait that's cancelled or runs out of time ends without a delete. A takeover
// of another object isn't waited for.
func TestSettleStopsWaiting(t *testing.T) {
	t.Parallel()
	var marks takeovers
	marks.begin("uid", "a")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	late, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "out of time": late} {
		if got := marks.settle(ctx, deletedObject{uid: "uid"}, ""); got != beingTaken {
			t.Errorf("%s: settled as %d, want %d", name, got, beingTaken)
		}
	}
	if got := marks.settle(cancelled, deletedObject{uid: "another"}, ""); got != nothingTaken {
		t.Errorf("another object: settled as %d, want %d", got, nothingTaken)
	}
}

// A delete waits for a create that looks for an object at the same place, and
// ends as that search did.
func TestSettleFollowsTheSearch(t *testing.T) {
	t.Parallel()
	const uid, at = "uid", "network/region/project//one"
	for name, tc := range map[string]struct {
		end  func(marks *takeovers, looks *search)
		want deleteFate
	}{
		"takes nothing": {end: func(_ *takeovers, looks *search) { takesNothing(withSearch(t.Context(), looks)) }, want: nothingTaken},
		"fails":         {end: func(_ *takeovers, looks *search) { looks.end(true) }, want: takeoverFailed},
		"fails after it settled": {end: func(_ *takeovers, looks *search) {
			looks.end(false)
			looks.end(true)
		}, want: nothingTaken},
		"takes the object": {end: func(marks *takeovers, looks *search) {
			marks.begin(uid, "a")
			marks.end("a", true)
			looks.end(false)
		}, want: leavesObject},
		"fails to take the object": {end: func(marks *takeovers, looks *search) {
			marks.begin(uid, "a")
			marks.end("a", false)
			looks.end(true)
		}, want: takeoverFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var marks takeovers
			looks := marks.lookFor(at)
			for place, want := range map[string]deleteFate{at: beingTaken, "network/region/project//another": goesOut, "": goesOut} {
				done, fate := marks.startDelete(deletedObject{uid: uid, at: place}, "")
				if done(); fate != want {
					t.Errorf("a delete at %q is %d during the search, want %d", place, fate, want)
				}
			}
			fate := make(chan deleteFate, 1)
			go func() { fate <- marks.settle(t.Context(), deletedObject{uid: uid, at: at}, "") }()
			select {
			case got := <-fate:
				t.Fatalf("settled as %d during the search", got)
			case <-time.After(10 * time.Millisecond):
			}
			tc.end(&marks, looks)
			if got := <-fate; got != tc.want {
				t.Errorf("settled as %d, want %d", got, tc.want)
			}
		})
	}
}

// The refusal says whether the takeover failed or is still under way.
func TestBeingTakenErrorSaysWhy(t *testing.T) {
	t.Parallel()
	for failed, why := range map[bool]string{true: "that create failed", false: "still looking for it or taking it over"} {
		var diags diag.Diagnostics
		addBeingTakenError(nameCluster, "one", failed, &diags)
		if got := diags.Errors(); len(got) != 1 || !strings.Contains(got[0].Detail(), why) || !strings.Contains(got[0].Detail(), "Nothing was deleted") {
			t.Errorf("failed %t: %v, want %q", failed, got, why)
		}
	}
}

// A delete that has no timeout of its own gets the provider's.
func TestTakeoverWaitIsBounded(t *testing.T) {
	t.Parallel()
	m := &Meta{Wait: waitConfig{Timeout: time.Minute}}
	ctx, cancel := m.takeoverWait(t.Context())
	defer cancel()
	if deadline, bounded := ctx.Deadline(); !bounded || time.Until(deadline) > time.Minute {
		t.Errorf("the wait ends at %v, bounded: %t, want within a minute", deadline, bounded)
	}
	short, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	kept, done := m.takeoverWait(short)
	defer done()
	if deadline, _ := kept.Deadline(); time.Until(deadline) > time.Second {
		t.Errorf("the wait ends at %v, want the delete's own second", deadline)
	}
}
