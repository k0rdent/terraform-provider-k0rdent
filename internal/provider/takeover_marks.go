package provider

import (
	"context"
	"sync"
	"time"
)

// takeovers tracks object ownership for the lifetime of this provider process
// because each walk sees only its own plans. A create can adopt an object
// scheduled for deletion in the same run, as in a create_before_destroy
// replacement. The old row's delete must then preserve the
// object for the new row.
//
// If a takeover is still in progress, the delete waits for it to end. A delete
// that failed at once would leave two rows for one object, and a later run may
// refresh the old row before it knows of the new one. A create can wait for a
// reserved delete only before it has a takeover mark, and ends its search first.
type takeovers struct {
	mu sync.Mutex
	// marks has the mark of the last row that took each UID over and was saved.
	marks map[string]string
	// running has each takeover under way, by its mark.
	running map[string]runningTakeover
	// searches has each create that may still take an object over.
	searches map[*search]bool
	// deleting also remembers when the last reservation ended, to catch a
	// lookup that began before the delete finished and returned its old UID.
	deleting map[string]*reservedDeletes
}

type reservedDeletes struct {
	uid     string
	count   int
	ended   chan struct{}
	endedAt time.Time
	fate    deleteFate // Read after ended closes.
}

type runningTakeover struct {
	uid string
	// ended closes once the create has saved its row or failed.
	ended chan struct{}
}

// failedCreates has the places and UIDs of the creates that failed in one apply
// before they settled who has the object. A delete that starts after such a
// create has to know of it. It's per walk, so a later apply starts without it.
// The lock of takeovers guards it.
type failedCreates map[string]bool

func (f failedCreates) add(keys ...string) {
	for _, key := range keys {
		if key != "" && f != nil {
			f[key] = true
		}
	}
}

func (f failedCreates) hit(held deletedObject) bool {
	return f[held.uid] || f[held.at] || !held.deposed && f[missed+held.uid]
}

// missed goes before the UID that a create named and didn't find at its place.
const missed = "missed "

// refusedCreatePlan marks a UID when the provider refused its create at plan.
const refusedCreatePlan = "refused create plan "

// begin registers a claim or returns the reservation of local deletes in
// progress or overlapping the lookup. checked is a reservation the create
// already waited for.
func (t *takeovers) begin(uid, mark string, lookedAt time.Time, checked *reservedDeletes) *reservedDeletes {
	t.mu.Lock()
	defer t.mu.Unlock()
	if deletes := t.deleting[uid]; deletes != nil && deletes != checked &&
		(deletes.count > 0 || !lookedAt.IsZero() && !deletes.endedAt.Before(lookedAt)) {
		return deletes
	}
	if t.running == nil {
		t.running = map[string]runningTakeover{}
	}
	t.running[mark] = runningTakeover{uid: uid, ended: make(chan struct{})}
	return nil
}

// end completes a takeover. If the create saved no row, the provider discards
// the takeover record, and failed remembers the object.
func (t *takeovers) end(mark string, saved bool, failed failedCreates) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	taken, found := t.running[mark]
	if !found {
		return ""
	}
	delete(t.running, mark)
	defer close(taken.ended)
	if !saved {
		failed.add(taken.uid)
		return taken.uid
	}
	if t.marks == nil {
		t.marks = map[string]string{}
	}
	t.marks[taken.uid] = mark
	return taken.uid
}

func (t *takeovers) saved(uid, mark string) bool {
	taken, found := t.marks[uid]
	return found && taken != mark
}

// tookOver reports whether this apply saved a different row for this object.
func (t *takeovers) tookOver(uid, mark string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.saved(uid, mark)
}

// deletedObject is the object of a row that's deleted. at is its place, as placeOf
// names it, or "" for a kind whose creates don't register one. deposed is set for
// the old copy of a create_before_destroy replacement. Its configuration can
// still name the object in `adopt_uid` after an earlier takeover.
type deletedObject struct {
	uid, at string
	deposed bool
}

// lookFor registers a create that is about to look for its object at this place.
// Until the search ends, a delete of what's there waits, because the create may
// take the object over. A search that the context already has gets the place.
func (t *takeovers) lookFor(ctx context.Context, at string) *search {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := ctx.Value(searchKey{}).(*search); ok && t.searches[s] {
		s.at = at
		return s
	}
	return t.register(&search{of: t, at: at})
}

// lookForUID registers a create that names its object by UID.
func (t *takeovers) lookForUID(uid string) *search {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.register(&search{of: t, uid: uid})
}

func (t *takeovers) register(s *search) *search {
	if t.searches == nil {
		t.searches = map[*search]bool{}
	}
	s.ended = make(chan struct{})
	t.searches[s] = true
	return s
}

// search is a create that hasn't settled yet whether it takes an object over. It
// knows the object's place, its UID or both.
type search struct {
	of      *takeovers
	at, uid string
	ended   chan struct{}
	// failed belongs to the walk of a create that names a UID.
	failed failedCreates
}

func (s *search) meets(held deletedObject) bool {
	return s.at != "" && s.at == held.at || s.uid != "" && s.uid == held.uid
}

// end settles a search once. Later calls change nothing.
func (s *search) end() { s.settle(nil) }

// fail ends a search without an answer, and failed remembers what it looked for.
func (s *search) fail(failed failedCreates) { s.settle(failed) }

// finishPlan remembers a plan refusal before the waiting delete can continue.
func (s *search) finishPlan(refused bool) {
	if s == nil || !refused {
		s.end()
		return
	}
	s.settle(s.failed, refusedCreatePlan+s.uid)
}

func (s *search) settle(failed failedCreates, extra ...string) {
	if s == nil {
		return
	}
	s.of.mu.Lock()
	defer s.of.mu.Unlock()
	if !s.of.searches[s] {
		return
	}
	delete(s.of.searches, s)
	failed.add(s.at, s.uid)
	failed.add(extra...)
	close(s.ended)
}

func (t *takeovers) createPlanRefused(uid string, failed failedCreates) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return failed[refusedCreatePlan+uid]
}

type searchKey struct{}

func withSearch(ctx context.Context, s *search) context.Context {
	return context.WithValue(ctx, searchKey{}, s)
}

// takesNothing ends the search of a create that can't take an object over: none
// has its ID, or the one that does isn't its own or is going away.
func takesNothing(ctx context.Context) {
	if s, ok := ctx.Value(searchKey{}).(*search); ok {
		s.end()
	}
}

// resumeSearch protects the new lookup after a create has waited for a delete.
func resumeSearch(ctx context.Context) {
	if s, ok := ctx.Value(searchKey{}).(*search); ok && s != nil {
		s.of.mu.Lock()
		defer s.of.mu.Unlock()
		s.of.register(s)
	}
}

// missesUID is takesNothing for a create whose place doesn't have the object that
// it names by UID. If this apply deletes that object for another address, the
// delete has to keep it.
func missesUID(ctx context.Context) {
	s, ok := ctx.Value(searchKey{}).(*search)
	if !ok || s == nil {
		return
	}
	if s.uid != "" {
		s.of.mu.Lock()
		s.failed.add(missed + s.uid)
		s.of.mu.Unlock()
	}
	s.end()
}

// unclaimed reports whether nothing in this apply has touched the object so far.
func (t *takeovers) unclaimed(held deletedObject, mark string, failed failedCreates) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.saved(held.uid, mark) && t.pending(held) == nil && !failed.hit(held)
}

// startDelete says whether the delete of a row goes out. If it does, nothing
// can take the object over until done is called with the delete's disposition.
// failed has the creates that failed earlier in this apply.
func (t *takeovers) startDelete(held deletedObject, mark string, failed failedCreates) (done func(deleteFate), fate deleteFate) {
	nothing := func(deleteFate) {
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
	if failed.hit(held) {
		return nothing, takeoverFailed
	}
	if t.deleting == nil {
		t.deleting = map[string]*reservedDeletes{}
	}
	deletes := t.deleting[held.uid]
	if deletes == nil || deletes.count == 0 {
		deletes = &reservedDeletes{uid: held.uid, ended: make(chan struct{}), fate: leavesObject}
		t.deleting[held.uid] = deletes
	}
	deletes.count++
	return func(fate deleteFate) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if fate == goesOut || deletes.fate == leavesObject {
			deletes.fate = fate
		}
		deletes.count--
		if deletes.count == 0 {
			deletes.endedAt = time.Now()
			close(deletes.ended)
		}
	}, goesOut
}

// pending closes once a create that is taking the object over, or that may do so,
// has ended. It's nil without one. The caller holds the lock.
func (t *takeovers) pending(held deletedObject) <-chan struct{} {
	for _, taken := range t.running {
		if taken.uid == held.uid {
			return taken.ended
		}
	}
	for s := range t.searches {
		if s.meets(held) {
			return s.ended
		}
	}
	return nil
}

// deletes reports whether this process is deleting the object.
func (t *takeovers) deletes(uid string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	deletes := t.deleting[uid]
	return deletes != nil && deletes.count > 0
}

func (t *takeovers) underWay(held deletedObject) <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pending(held)
}

// await waits until no create is taking the object over or may still do so. It
// reports false if ctx ends first. startDelete then says how they ended.
func (t *takeovers) await(ctx context.Context, held deletedObject) bool {
	for ended := t.underWay(held); ended != nil; ended = t.underWay(held) {
		select {
		case <-ended:
		case <-ctx.Done():
			return false
		}
	}
	return true
}
