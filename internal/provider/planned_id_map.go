package provider

import (
	"context"
	"strings"
	"sync"
	"time"
)

// plannedIDs tracks IDs retained or created during a walk so the provider can
// detect conflicting addresses. Terraform configures the provider separately
// for each plan and apply, so the map on Meta covers one walk. A `-target` run
// may omit a conflicting address.
type plannedIDs struct {
	mu   sync.Mutex
	byID map[plannedID]*plannedUse
	rows map[string]*heldRows // by UID
	// next has the new ID of each row that this walk replaces by one with another.
	next map[plannedID]plannedID
	// unplanned counts the refreshed rows at each ID whose plan hasn't come. The
	// plan of a tainted row comes as a create that doesn't name the row, so its
	// count stays.
	unplanned map[plannedID]int
	// planned closes when the plan of a row comes, and when undecided is set.
	planned chan struct{}
	// undecided is set once a create was refused because the plan of another
	// row didn't come. The walk fails with that, so no later create waits.
	undecided bool
	// adoptions has the new addresses that name an object in `adopt_uid`, and
	// going the rows that this walk removes or replaces, both by UID. present
	// has the rows whose plan could still become a replacement.
	adoptions map[string][]namedCreate
	going     map[string]goingRow
	present   map[string]goingRow
	// live has the new IDs of replacements that the platform already has.
	live map[plannedID]bool
}

type plannedID struct {
	kind, region, project, parent, id string
}

type plannedUse struct {
	uid     string // the row in state that has this ID
	kept    bool
	creates int
	// fresh is a create that names no row, for a new address or a tainted row.
	fresh bool
	// moving says that a row gives this ID up again after an earlier apply kept
	// it, because the object hadn't reached its new address.
	moving bool
}

// heldRows counts state rows with the same UID. Two rows can result from an
// interrupted create_before_destroy replacement or from importing one object
// at two addresses.
type heldRows struct {
	id plannedID
	// latest is the greatest takeover mark among the rows.
	latest string
	// latestDrop is the greatest takeover mark among planned deletes.
	latestDrop string
	// twoMarks records distinct takeover marks for the object.
	twoMarks bool
	// read counts rows refreshed during this walk. kept and deleted count rows
	// the plan retains or removes.
	read, kept, deleted int
	// droppedMarks distinguishes the planned deletes of different rows for one UID.
	droppedMarks map[string]struct{}
	// A replacement can delete the object without a planned delete.
	replaced bool
	// settled counts the kept rows whose plan is final, and changed says that one
	// of those plans isn't its state.
	settled int
	changed bool
	// moving says that an earlier apply kept one of the rows for the object's sake.
	moving bool
	// known is the lowest row count observed by any planned delete, or zero if
	// no delete was planned.
	known int
	// told counts the older rows whose refresh met this object's latest one.
	told int
	// left counts deletes that left the object for another row. sent counts
	// deletes cleared to proceed.
	left, sent int
}

// seen counts rows observed in this walk. Terraform refreshes either all of
// these rows or none.
func (h *heldRows) seen() int { return max(h.read, h.kept+h.deleted) }

// shared says that another row stays beside one of these.
func (h *heldRows) shared() bool { return h.kept > 1 || h.kept > 0 && h.replaced }

func (u *plannedUse) shared() bool {
	return u.creates > 1 || u.kept && u.creates > 0
}

func (p *plannedIDs) use(id plannedID) *plannedUse {
	if p.byID == nil {
		p.byID = map[plannedID]*plannedUse{}
	}
	if p.byID[id] == nil {
		p.byID[id] = &plannedUse{}
	}
	return p.byID[id]
}

func (p *plannedIDs) held(uid, mark string) *heldRows {
	if p.rows == nil {
		p.rows = map[string]*heldRows{}
	}
	if p.rows[uid] == nil {
		p.rows[uid] = &heldRows{}
	}
	rows := p.rows[uid]
	rows.twoMarks = rows.twoMarks || mark != "" && rows.latest != "" && mark != rows.latest
	rows.latest = max(rows.latest, mark)
	return rows
}

// read records the refresh of a row with this UID and takeover mark.
func (p *plannedIDs) read(uid, mark string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, mark)
	rows.read++
	return rows.read
}

// holds reports whether a row this walk has met has the object.
func (p *plannedIDs) holds(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.rows[uid]
	return rows != nil && rows.seen() > 0
}

// met is how many rows for the object this walk has met.
func (p *plannedIDs) met(uid string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held(uid, "").seen()
}

// stays reports whether this walk planned a row for the object that isn't
// deleted, or that a create replaces.
func (p *plannedIDs) stays(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.rows[uid]
	return rows != nil && (rows.kept > 0 || rows.replaced)
}

// confirmed reports whether this walk refreshed the object's rows or
// encountered two rows for it. Otherwise the only evidence of another row
// comes from an earlier command.
func (p *plannedIDs) confirmed(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, "")
	return rows.read > 0 || rows.seen() > 1
}

// others counts other rows when a takeover mark shows the object is shared.
// With two marks, either row can be the one that took over last. The count is
// useful during this command, but either row could be the sole survivor later.
func (p *plannedIDs) others(uid, mark string) (count int, currentOnly bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rows := p.held(uid, mark); rows.twoMarks || rows.latest > mark {
		rows.told++
		return rows.seen() - 1, rows.twoMarks
	}
	return 0, false
}

type rowConflict uint8

const (
	noConflict rowConflict = iota
	// sharedID is a create that has the row's ID too.
	sharedID
	// twoRowsStay is a second row with the same UID that stays or is replaced,
	// if the plan changes, replaces or deletes any row for the object.
	twoRowsStay
	// twoRowsSame is twoRowsStay in a plan that changes none of the rows.
	twoRowsSame
	// objectGoes flags a planned delete that could remove an object
	// another row will keep.
	objectGoes
	// objectStays flags a planned delete of an older row that leaves the object
	// to a newer one, unless the newer one is known to go too.
	objectStays
	// laterRowGoes flags a planned deletion of the row that most recently took
	// ownership. An interrupted replacement keeps that row, so the provider
	// can reject the deletion.
	laterRowGoes
	// movingRowGoes is a delete of a row that an earlier apply kept, because it
	// couldn't tell whether the object had reached its new address.
	movingRowGoes
	// markedRowGoes is a delete planned before it counted the row that stays.
	// Both rows have marks, and their order doesn't warrant a refusal.
	markedRowGoes
)

// row records the plan of a row in state that isn't deleted. kept says that its ID
// stays. settle finds a second row, once it's known what the plan changes.
func (p *plannedIDs) row(id plannedID, uid, mark string, kept bool) rowConflict {
	p.mu.Lock()
	defer p.mu.Unlock()
	use, rows := p.use(id), p.held(uid, mark)
	use.uid, use.kept, rows.id = uid, kept, id
	rows.kept++
	p.wake()
	switch {
	case rows.shared():
		return noConflict
	case use.shared():
		return sharedID
	case rows.known > 0 && rows.known < rows.seen():
		if kept && rows.moving {
			return movingRowGoes
		}
		if rows.twoMarks {
			if kept && mark != "" && mark < rows.latestDrop && !takeoverMarkInFuture(rows.latestDrop) {
				return laterRowGoes
			}
			return markedRowGoes
		}
		if kept && mark < rows.latest {
			return laterRowGoes
		}
		return objectGoes
	}
	return noConflict
}

const takeoverTimeLayout = "20060102T150405.000000000"

// A timestamp ahead of this runner is evidence of clock skew. Past timestamps
// are compared in their recorded order.
func takeoverMarkInFuture(mark string) bool {
	stamp, _, _ := strings.Cut(mark, "-")
	takenAt, err := time.Parse(takeoverTimeLayout, stamp)
	return err == nil && takenAt.After(time.Now())
}

// stopped records that an earlier apply kept a row with this UID, because the
// object was moving to another address.
func (p *plannedIDs) stopped(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held(uid, "").moving = true
}

// givesUp records that such a row leaves its ID for good. It reports whether
// another address creates that ID in this plan.
func (p *plannedIDs) givesUp(id plannedID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	use := p.use(id)
	use.moving = true
	return use.creates > 0
}

// movesAgain is the ID that such a row gives up while another address creates
// it, if this create or the row it replaces is one of the two.
func (p *plannedIDs) movesAgain(id plannedID, replaced string) (plannedID, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := []plannedID{id}
	if prior := p.rows[replaced]; prior != nil {
		ids = append(ids, prior.id)
	}
	for _, at := range ids {
		if use := p.byID[at]; use != nil && use.moving && use.creates > 0 {
			return at, true
		}
	}
	return plannedID{}, false
}

// drop records a planned row deletion and returns how many other rows must
// release the object before the provider may delete it. The count includes all
// other rows because any retained row prevents deletion. recorded is the count
// from refresh. During apply, Terraform replans a deposed copy's deletion
// using only its refreshed row. After a takeover, only the
// recorded count is reliable.
func (p *plannedIDs) drop(uid, mark string, recorded int) (leave int, conflict rowConflict) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, mark)
	rows.deleted++
	if rows.droppedMarks == nil {
		rows.droppedMarks = make(map[string]struct{})
	}
	rows.droppedMarks[mark] = struct{}{}
	rows.latestDrop = max(rows.latestDrop, mark)
	p.wake()
	known := recorded + 1
	if rows.latest == mark {
		known = max(known, rows.seen())
	}
	if rows.known == 0 || known < rows.known {
		rows.known = known
	}
	switch {
	case rows.shared():
		conflict = twoRowsStay
	case rows.kept > 0 && known < rows.seen():
		conflict = objectGoes
		if rows.moving {
			conflict = movingRowGoes
		}
	case known > 1 && rows.read > 1 && mark < rows.latest && (rows.kept > 0 || rows.deleted == 1):
		conflict = objectStays
	}
	return max(known, rows.seen()) - 1, conflict
}

// replanned reports whether this walk planned a delete of the object's row. In an
// apply, Terraform does that for a deposed copy alone.
func (p *plannedIDs) replanned(uid, mark string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rows := p.rows[uid]; rows != nil {
		_, dropped := rows.droppedMarks[mark]
		return dropped
	}
	return false
}

// settle records the final plan of a row that row recorded. The last row of an
// object says whether the plan leaves all of them alone.
func (p *plannedIDs) settle(uid string, changed bool) (plannedID, rowConflict) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.rows[uid]
	if rows == nil {
		return plannedID{}, noConflict
	}
	rows.settled++
	rows.changed = rows.changed || changed
	switch {
	case !rows.shared():
		return rows.id, noConflict
	case rows.changed || rows.replaced || rows.deleted > 0:
		return rows.id, twoRowsStay
	case rows.settled < rows.kept:
		return rows.id, noConflict
	}
	return rows.id, twoRowsSame
}

type deleteFate uint8

const (
	// goesOut is a delete that removes the object.
	goesOut deleteFate = iota
	// leavesObject is a delete that leaves the object to another row.
	leavesObject
	// cannotTell is a delete that has only an old count of the other rows.
	cannotTell
	// beingTaken is a delete during a takeover of its object for another row.
	beingTaken
	// takeoverFailed is a delete in an apply whose create of the object failed.
	takeoverFailed
	// deleteUnfinished is a reserved delete with an unconfirmed outcome.
	deleteUnfinished
)

// deletes determines the outcome of a row deletion and counts it. others is
// the number of rows that must release the object first. oldCount means only
// an earlier command observed those rows. The provider trusts the count for a
// deposed copy because Terraform replans its deletion during apply using the
// row refreshed by this command.
func (p *plannedIDs) deletes(uid string, others int, oldCount bool) deleteFate {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, "")
	switch {
	case rows.left >= others:
		rows.sent++
		return goesOut
	case oldCount && rows.seen()+rows.left+rows.sent == 0:
		return cannotTell
	}
	rows.left++
	return leavesObject
}

// create records a create, and reports whether another address has the ID.
// replaced is the UID of the row this create replaces. That row's own plan came
// first, and couldn't tell yet that it's a replacement.
func (p *plannedIDs) create(id plannedID, replaced string) (shared bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	use := p.use(id)
	if prior, planned := p.rows[replaced]; planned && prior.kept > 0 && replaced != "" {
		prior.kept--
		prior.settled--
		prior.replaced = true
		p.use(prior.id).kept = false
		if prior.id != id {
			p.use(prior.id).moving = p.use(prior.id).moving || prior.moving
			if p.next == nil {
				p.next = map[plannedID]plannedID{}
			}
			p.next[prior.id] = id
		}
	}
	use.creates++
	use.fresh = use.fresh || replaced == ""
	return use.shared()
}

// replacesBeside reports whether the row that a create replaces has another row
// for its object, which stays, and where that is. The plan of either row alone
// couldn't tell, if `-replace` is all that changes.
func (p *plannedIDs) replacesBeside(replaced string) (plannedID, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.rows[replaced]
	if rows == nil || !rows.replaced || !rows.shared() {
		return plannedID{}, false
	}
	return rows.id, true
}

// exchange follows the new IDs of the replaced rows from this one. It returns
// the IDs that the rows pass around if that leads back, and nil otherwise. The
// row that's planned last closes the circle, whatever the order.
func (p *plannedIDs) exchange(id plannedID) []plannedID {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := []plannedID{id}
	for at, found := p.next[id]; found && len(ids) <= len(p.next); at, found = p.next[at] {
		if at == id {
			return ids
		}
		ids = append(ids, at)
	}
	return nil
}

// refreshed records a row that this walk's refresh kept at this ID.
func (p *plannedIDs) refreshed(id plannedID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unplanned == nil {
		p.unplanned = map[plannedID]int{}
	}
	p.unplanned[id]++
}

// reached records that the plan of a row at this ID has come.
func (p *plannedIDs) reached(id plannedID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unplanned[id] == 0 {
		return
	}
	p.unplanned[id]--
	p.wake()
}

func (p *plannedIDs) wake() {
	if p.planned != nil {
		close(p.planned)
		p.planned = nil
	}
}

// refuseOnce reports whether this create is the first to give up its wait.
func (p *plannedIDs) refuseOnce() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.undecided {
		return false
	}
	p.undecided = true
	p.wake()
	return true
}

// openExchange looks for an exchange that a tainted row hides. Replaced rows pass
// their IDs on from a create that names no row to an ID whose own row hasn't
// been planned. If that row is tainted and such a create is its plan, the IDs go
// round. It returns those IDs, and changed closes when another row's plan comes.
func (p *plannedIDs) openExchange() (ids []plannedID, changed <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.undecided {
		return nil, nil
	}
	passedOn := make(map[plannedID]bool, len(p.next))
	for _, next := range p.next {
		passedOn[next] = true
	}
	for first := range p.next {
		if passedOn[first] || !p.use(first).fresh {
			continue
		}
		ids = []plannedID{first}
		for next, found := p.next[first]; found && len(ids) <= len(p.next); next, found = p.next[next] {
			ids = append(ids, next)
		}
		if p.unplanned[ids[len(ids)-1]] > 0 {
			if p.planned == nil {
				p.planned = make(chan struct{})
			}
			return ids, p.planned
		}
	}
	return nil, nil
}

// awaitExchange is openExchange once the plans that are under way have come. A
// row that Terraform has refreshed is planned next, before anything else in its
// turn, so only a tainted row is still open when the limit ends. The first create
// whose limit ends gets the IDs, and every other one goes on.
func (p *plannedIDs) awaitExchange(ctx context.Context) []plannedID {
	limit, cancel := context.WithTimeout(ctx, plansSettle)
	defer cancel()
	for {
		ids, changed := p.openExchange()
		if ids == nil {
			return nil
		}
		select {
		case <-changed:
		case <-limit.Done():
			if ctx.Err() == nil && !p.refuseOnce() {
				return nil
			}
			return ids
		}
	}
}

// plansSettle is how long the plan of a refreshed row can take to come.
// Terraform only evaluates the configuration in between.
const plansSettle = 10 * time.Second

func (p *plannedIDs) creates(id plannedID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	use := p.byID[id]
	return use != nil && use.creates > 0
}

// heldRow is a row in state, as the plans of one walk compare it.
type heldRow struct {
	plannedID

	uid, mark string
}

// namedCreate is a planned create at an address that names an object by UID.
type namedCreate struct {
	at plannedID
	// placed is false while the plan doesn't know all of at.
	placed bool
}

// goingRow is a row that this plan removes or replaces.
type goingRow struct {
	at       plannedID
	replaced bool
	// leftover says that the row names its own object in `adopt_uid`, as it does
	// after a takeover. A new address can have copied that line by accident.
	leftover bool
}

// adopts records a new address that names uid, and returns the row that this
// plan removes the object with, if that plan has come.
func (p *plannedIDs) adopts(uid string, by namedCreate) (goingRow, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.adoptions == nil {
		p.adoptions = map[string][]namedCreate{}
	}
	p.adoptions[uid] = append(p.adoptions[uid], by)
	row, goes := p.going[uid]
	return row, goes
}

// goes records a row that this plan removes, and returns the new addresses that
// name its object and were planned before it.
func (p *plannedIDs) goes(uid string, row goingRow) []namedCreate {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.going == nil {
		p.going = map[string]goingRow{}
	}
	p.going[uid] = row
	return p.adoptions[uid]
}

// remember records a row that the configuration keeps. Terraform plans it a second
// time, without its state, if it has to be replaced.
func (p *plannedIDs) remember(uid string, row goingRow) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.present == nil {
		p.present = map[string]goingRow{}
	}
	p.present[uid] = row
}

func (p *plannedIDs) remembered(uid string) (goingRow, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	row, met := p.present[uid]
	return row, met
}
