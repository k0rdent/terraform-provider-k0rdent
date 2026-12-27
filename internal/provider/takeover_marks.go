package provider

import "sync"

// takeovers is what this provider process has taken over. A create can bind
// the object of a row that the same run is about to delete, such as the old
// copy of a create_before_destroy replacement. That delete then has to leave
// the object to its new row. It's kept for the life of the process, because a
// walk only knows its own plans.
//
// Nobody waits here. If a delete meets a takeover that's still under way, it
// can't tell whether a row will have the object, so it fails and keeps its own.
type takeovers struct {
	mu sync.Mutex
	// marks has the mark of the last row that took each UID over and was saved.
	marks map[string]string
	// running has the UID of each takeover under way, by its mark.
	running map[string]string
	// deleting counts the deletes under way for each UID.
	deleting map[string]int
}

// begin reports false while this process deletes the object for another row.
func (t *takeovers) begin(uid, mark string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.deleting[uid] > 0 {
		return false
	}
	if t.running == nil {
		t.running = map[string]string{}
	}
	t.running[mark] = uid
	return true
}

// end is the end of a takeover. If it saved no row, nothing is left of it.
func (t *takeovers) end(mark string, saved bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	uid, found := t.running[mark]
	if !found {
		return
	}
	delete(t.running, mark)
	if !saved {
		return
	}
	if t.marks == nil {
		t.marks = map[string]string{}
	}
	t.marks[uid] = mark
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
	nothing := func() {}
	if t == nil || uid == "" {
		return nothing, goesOut
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.saved(uid, mark) {
		return nothing, leavesObject
	}
	for _, taken := range t.running {
		if taken == uid {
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
