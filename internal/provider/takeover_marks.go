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

// startDelete says whether the delete of a row goes out. If it does, nothing
// can take the object over until done is called.
func (t *takeovers) startDelete(uid, mark string) (done func(), fate deleteFate) {
	nothing := func() {
		// This path did not register a delete to release.
	}
	if t == nil || uid == "" {
		return nothing, goesOut
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.saved(uid, mark) {
		return nothing, leavesObject
	}
	for _, taken := range t.running {
		if taken.uid == uid {
			return nothing, beingTaken
		}
	}
	if t.deleting == nil {
		t.deleting = map[string]int{}
	}
	t.deleting[uid]++
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.deleting[uid]--
	}, goesOut
}

// settle waits until no takeover of uid is under way, and says what the delete
// that met one does then. The old row leaves the object to a takeover that saved
// its row. After one that failed, or a wait that ran out, the delete doesn't go
// out, because this row may be the only one left with the object.
func (t *takeovers) settle(ctx context.Context, uid, mark string) deleteFate {
	for {
		ended := t.underWay(uid)
		if ended == nil {
			break
		}
		select {
		case <-ended:
		case <-ctx.Done():
			return beingTaken
		}
	}
	if t.heldElsewhere(uid, mark) {
		return leavesObject
	}
	return takeoverFailed
}

func (t *takeovers) underWay(uid string) <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, taken := range t.running {
		if taken.uid == uid {
			return taken.ended
		}
	}
	return nil
}
