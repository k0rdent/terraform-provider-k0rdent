package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// settled is how the delete that waits for the creates ends.
func (t *takeovers) settled(ctx context.Context, held deletedObject, failed failedCreates) deleteFate {
	done, fate := t.startDelete(held, "", failed)
	for fate == beingTaken && t.await(ctx, held) {
		done, fate = t.startDelete(held, "", failed)
	}
	done(fate)
	return fate
}

// The delete of an old row ends as the takeover it waited for did.
func TestSettleFollowsTheTakeover(t *testing.T) {
	t.Parallel()
	const uid = "uid"
	for name, tc := range map[string]struct {
		saved []bool // One takeover each. All of them run at once.
		want  deleteFate
	}{
		"none under way":            {want: goesOut},
		"saved":                     {saved: []bool{true}, want: leavesObject},
		"failed":                    {saved: []bool{false}, want: takeoverFailed},
		"one saved, a later failed": {saved: []bool{true, false}, want: leavesObject},
		"one failed, a later saved": {saved: []bool{false, true}, want: leavesObject},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var marks takeovers
			failed := failedCreates{}
			for i := range tc.saved {
				if marks.begin(uid, string(rune('a'+i)), time.Time{}, nil) != nil {
					t.Fatal("the takeover didn't begin")
				}
			}
			fate := make(chan deleteFate, 1)
			go func() { fate <- marks.settled(t.Context(), deletedObject{uid: uid}, failed) }()
			for i, saved := range tc.saved {
				select {
				case got := <-fate:
					t.Fatalf("settled as %d with takeover %d still under way", got, i)
				case <-time.After(10 * time.Millisecond):
				}
				marks.end(string(rune('a'+i)), saved, failed)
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
	marks.begin("uid", "a", time.Time{}, nil)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	late, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "out of time": late} {
		if got := marks.settled(ctx, deletedObject{uid: "uid"}, nil); got != beingTaken {
			t.Errorf("%s: settled as %d, want %d", name, got, beingTaken)
		}
	}
	if got := marks.settled(cancelled, deletedObject{uid: "another"}, nil); got != goesOut {
		t.Errorf("another object: settled as %d, want %d", got, goesOut)
	}
}

// A delete waits for a create that looks for an object at the same place, and
// ends as that search did. It ends the same way if it starts after the search in
// the same apply. A later apply doesn't know of the failure.
func TestSettleFollowsTheSearch(t *testing.T) {
	t.Parallel()
	const uid, at = "uid", "network/region/project//one"
	for name, tc := range map[string]struct {
		end  func(marks *takeovers, looks *search, failed failedCreates)
		want deleteFate
	}{
		"takes nothing": {end: func(_ *takeovers, looks *search, _ failedCreates) { takesNothing(withSearch(t.Context(), looks)) }, want: goesOut},
		"fails":         {end: func(_ *takeovers, looks *search, failed failedCreates) { looks.fail(failed) }, want: takeoverFailed},
		"fails after it settled": {end: func(_ *takeovers, looks *search, failed failedCreates) {
			looks.end()
			looks.fail(failed)
		}, want: goesOut},
		"takes the object": {end: func(marks *takeovers, looks *search, failed failedCreates) {
			marks.begin(uid, "a", time.Time{}, nil)
			marks.end("a", true, failed)
			looks.end()
		}, want: leavesObject},
		"fails to take the object": {end: func(marks *takeovers, looks *search, failed failedCreates) {
			marks.begin(uid, "a", time.Time{}, nil)
			marks.end("a", false, failed)
			looks.fail(failed)
		}, want: takeoverFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var marks takeovers
			failed := failedCreates{}
			looks := marks.lookFor(t.Context(), at)
			for place, want := range map[string]deleteFate{at: beingTaken, "network/region/project//another": goesOut, "": goesOut} {
				done, fate := marks.startDelete(deletedObject{uid: uid, at: place}, "", failed)
				if done(fate); fate != want {
					t.Errorf("a delete at %q is %d during the search, want %d", place, fate, want)
				}
			}
			fate := make(chan deleteFate, 1)
			go func() { fate <- marks.settled(t.Context(), deletedObject{uid: uid, at: at}, failed) }()
			select {
			case got := <-fate:
				t.Fatalf("settled as %d during the search", got)
			case <-time.After(10 * time.Millisecond):
			}
			tc.end(&marks, looks, failed)
			if got := <-fate; got != tc.want {
				t.Errorf("settled as %d, want %d", got, tc.want)
			}
			if got := marks.settled(t.Context(), deletedObject{uid: uid, at: at}, failed); got != tc.want {
				t.Errorf("a delete after the search is %d, want %d", got, tc.want)
			}
			if got := marks.settled(t.Context(), deletedObject{uid: "uid-other", at: at + "/other"}, failed); got != goesOut {
				t.Errorf("the delete of another object is %d, want %d", got, goesOut)
			}
			if got := marks.settled(t.Context(), deletedObject{uid: uid, at: at}, failedCreates{}); tc.want == takeoverFailed && got != goesOut {
				t.Errorf("a delete in the next apply is %d, want %d", got, goesOut)
			}
		})
	}
}

// A create that names an object by UID and doesn't find it at its place holds up
// the delete of another address. The old copy of its own replacement still goes.
func TestAMissedUIDKeepsAnotherAddressesObject(t *testing.T) {
	t.Parallel()
	const uid = "uid"
	var marks takeovers
	failed := failedCreates{}
	looks := marks.lookForUID(uid)
	looks.failed = failed
	missesUID(withSearch(t.Context(), looks))
	for name, tc := range map[string]struct {
		held deletedObject
		want deleteFate
	}{
		"another address": {deletedObject{uid: uid}, takeoverFailed},
		"the old copy":    {deletedObject{uid: uid, deposed: true}, goesOut},
		"another object":  {deletedObject{uid: "uid-other"}, goesOut},
	} {
		if got := marks.settled(t.Context(), tc.held, failed); got != tc.want {
			t.Errorf("the delete of %s is %d, want %d", name, got, tc.want)
		}
	}
}

// The refusal says whether the takeover failed or is still under way.
func TestBeingTakenErrorSaysWhy(t *testing.T) {
	t.Parallel()
	for failed, why := range map[bool]string{true: "that create failed", false: "still looking for it or taking it over"} {
		var diags diag.Diagnostics
		addBeingTakenError(nameCluster, "one", keepObjectAdvice, failed, &diags)
		if got := diags.Errors(); len(got) != 1 || !strings.Contains(got[0].Detail(), why) || !strings.Contains(got[0].Detail(), "Nothing was deleted") ||
			!strings.Contains(got[0].Detail(), keepObjectAdvice) || strings.Contains(got[0].Detail(), "Apply again") {
			t.Errorf("failed %t: %v, want %q", failed, got, why)
		}
	}
}

// A create that names its object by UID holds a delete up without a place, and
// the place that it adds later belongs to the same search.
func TestASearchByUIDTakesThePlaceToo(t *testing.T) {
	t.Parallel()
	const uid, at = "uid", "network/region/project//one"
	var marks takeovers
	failed := failedCreates{}
	looks := marks.lookForUID(uid)
	if same := marks.lookFor(withSearch(t.Context(), looks), at); same != looks {
		t.Fatal("the place got a search of its own")
	}
	for _, held := range []deletedObject{{uid: uid}, {uid: "another", at: at}} {
		if _, fate := marks.startDelete(held, "", failed); fate != beingTaken {
			t.Errorf("a delete of %+v is %d during the search, want %d", held, fate, beingTaken)
		}
	}
	looks.fail(failed)
	for _, held := range []deletedObject{{uid: uid}, {uid: "another", at: at}} {
		if _, fate := marks.startDelete(held, "", failed); fate != takeoverFailed {
			t.Errorf("a delete of %+v is %d after the search failed, want %d", held, fate, takeoverFailed)
		}
	}
	if next := marks.lookFor(withSearch(t.Context(), looks), at); next == looks {
		t.Error("a search that ended was used again")
	}
}

// A delete that has no timeout of its own gets the provider's.
func TestTakeoverWaitIsBounded(t *testing.T) {
	t.Parallel()
	m := &Meta{Wait: waitConfig{Timeout: time.Minute}}
	ctx, cancel := m.Wait.takeoverWait(t.Context())
	defer cancel()
	if deadline, bounded := ctx.Deadline(); !bounded || time.Until(deadline) > time.Minute {
		t.Errorf("the wait ends at %v, bounded: %t, want within a minute", deadline, bounded)
	}
	short, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	kept, done := m.Wait.takeoverWait(short)
	defer done()
	if deadline, _ := kept.Deadline(); time.Until(deadline) > time.Second {
		t.Errorf("the wait ends at %v, want the delete's own second", deadline)
	}
}
