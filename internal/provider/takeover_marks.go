package provider

import (
	"context"
	"sync"
)

// takeovers tracks object ownership for the lifetime of this provider process
// because each walk sees only its own plans. A create can adopt an object
// scheduled for deletion in the same run, as in a create_before_destroy
// replacement. The old row's delete must then preserve the
// object for the new row.
//
// If a takeover is still in progress, the delete waits for it to end. A delete
// that failed at once would leave two rows for one object, and a later run may
// refresh the old row before it knows of the new one. A create never waits for a
// delete here, so the two can't wait for each other.
type takeovers struct {
	mu sync.Mutex
	// marks has the mark of the last row that took each UID over and was saved.
	marks map[string]string
	// running has each takeover under way, by its mark.
	running map[string]runningTakeover
	// searches has the place of each create that may still take an object over.
	searches map[*search]string
	// deleting counts the deletes under way for each UID.
	deleting map[string]int
}

type runningTakeover struct {
	uid string
	// ended closes once the create has saved its row or failed.
	ended chan struct{}
}

// begin reports false while this process deletes the object for another row.
func (t *takeovers) begin(uid, mark string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.deleting[uid] > 0 {
		return false
	}
	if t.running == nil {
		t.running = map[string]runningTakeover{}
	}
	t.running[mark] = runningTakeover{uid: uid, ended: make(chan struct{})}
	return true
}

// end completes a takeover. If the create saved no row, the provider discards
// the takeover record.
func (t *takeovers) end(mark string, saved bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	taken, found := t.running[mark]
	if !found {
		return
	}
	delete(t.running, mark)
	defer close(taken.ended)
	if !saved {
		return
	}
	if t.marks == nil {
		t.marks = map[string]string{}
	}
	t.marks[taken.uid] = mark
}

// heldElsewhere reports whether this process took uid over for a row other than
// the one with this mark.
func (t *takeovers) heldElsewhere(uid, mark string) bool {
	if t == nil || uid == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.saved(uid, mark)
}

func (t *takeovers) saved(uid, mark string) bool {
	taken, found := t.marks[uid]
	return found && taken != mark
}

// deletedObject is the object of a row that's deleted. at is its place, as placeOf
// names it, or "" for a kind whose creates don't register one.
type deletedObject struct{ uid, at string }

// lookFor registers a create that is about to look for its object at this place.
// Until the search ends, a delete of what's there waits, because the create may
// take the object over.
func (t *takeovers) lookFor(at string) *search {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.searches == nil {
		t.searches = map[*search]string{}
	}
	s := &search{of: t, ended: make(chan struct{})}
	t.searches[s] = at
	return s
}

// search is a create that hasn't settled yet whether it takes an object over.
type search struct {
	of    *takeovers
	ended chan struct{}
	// failed says that the create ended without an answer. It's set before ended
	// closes.
	failed bool
}

// end settles a search once. Later calls change nothing.
func (s *search) end(failed bool) {
	if s == nil {
		return
	}
	s.of.mu.Lock()
	defer s.of.mu.Unlock()
	if _, open := s.of.searches[s]; !open {
		return
	}
	delete(s.of.searches, s)
	s.failed = failed
	close(s.ended)
}

type searchKey struct{}

func withSearch(ctx context.Context, s *search) context.Context {
	return context.WithValue(ctx, searchKey{}, s)
}

// takesNothing ends the search of a create that can't take an object over: none
// has its ID, or the one that does isn't its own or is going away.
func takesNothing(ctx context.Context) {
	if s, ok := ctx.Value(searchKey{}).(*search); ok {
		s.end(false)
	}
}

// startDelete says whether the delete of a row goes out. If it does, nothing
// can take the object over until done is called.
func (t *takeovers) startDelete(held deletedObject, mark string) (done func(), fate deleteFate) {
	nothing := func() {
		// This path did not register a delete to release.
	}
	if t == nil || held.uid == "" {
		return nothing, goesOut
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.saved(held.uid, mark) {
		return nothing, leavesObject
	}
	if t.pending(held) != nil {
		return nothing, beingTaken
	}
	if t.deleting == nil {
		t.deleting = map[string]int{}
	}
	t.deleting[held.uid]++
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.deleting[held.uid]--
	}, goesOut
}

// awaited is a create that a delete waits for.
type awaited struct {
	ended  <-chan struct{}
	failed func() bool
}

// pending is a create that is taking the object over, or that may do so. The
// caller holds the lock.
func (t *takeovers) pending(held deletedObject) *awaited {
	for _, taken := range t.running {
		if taken.uid == held.uid {
			return &awaited{ended: taken.ended, failed: func() bool { return true }}
		}
	}
	for s, at := range t.searches {
		if held.at != "" && at == held.at {
			return &awaited{ended: s.ended, failed: func() bool { return s.failed }}
		}
	}
	return nil
}

func (t *takeovers) underWay(held deletedObject) *awaited {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pending(held)
}

// settle waits until no create is taking the object over or may still do so, and
// says what the delete that met one does then. The old row leaves the object to
// a takeover that saved its row. After one that failed, or a wait that ran out,
// the delete doesn't go out, because this row may be the only one left with the
// object. If every create settled that it takes nothing, the delete starts again.
func (t *takeovers) settle(ctx context.Context, held deletedObject, mark string) deleteFate {
	failed := false
	for w := t.underWay(held); w != nil; w = t.underWay(held) {
		select {
		case <-w.ended:
			failed = w.failed() || failed
		case <-ctx.Done():
			return beingTaken
		}
	}
	switch {
	case t.heldElsewhere(held.uid, mark):
		return leavesObject
	case failed:
		return takeoverFailed
	}
	return nothingTaken
}
