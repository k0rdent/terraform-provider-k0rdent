package provider

import "sync"

// plannedIDs records which IDs the plans of one run keep and create, so two
// addresses can't end up with one object. Terraform configures the provider
// again for each walk, so a map on Meta covers one plan or one apply. A run
// with `-target` plans only its targets, and can miss the second address.
type plannedIDs struct {
	mu   sync.Mutex
	byID map[plannedID]*plannedUse
	rows map[string]*heldRows // by UID
}

type plannedID struct {
	kind, region, project, parent, id string
}

type plannedUse struct {
	uid     string // the row in state that has this ID
	kept    bool
	creates int
}

// heldRows counts the rows in state that hold one UID. Two of them are the two
// halves of a stopped create_before_destroy replacement, or one object
// imported to two addresses.
type heldRows struct {
	id plannedID
	// latest is the greatest takeover mark among the rows.
	latest string
	// read are the rows this walk refreshed. kept and deleted are its plans.
	read, kept, deleted int
	// known is the smallest number of rows that a planned delete knew of, or
	// zero without one.
	known int
	// left are the deletes of this walk that left the object to another row,
	// and sent the ones that went ahead.
	left, sent int
}

// seen is how many rows this walk has met. A walk refreshes either all of them
// or none.
func (h *heldRows) seen() int { return max(h.read, h.kept+h.deleted) }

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
	p.rows[uid].latest = max(p.rows[uid].latest, mark)
	return p.rows[uid]
}

// read records the refresh of a row with this UID and takeover mark.
func (p *plannedIDs) read(uid, mark string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held(uid, mark).read++
}

// holds reports whether a row this walk has met has the object.
func (p *plannedIDs) holds(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.rows[uid]
	return rows != nil && rows.seen() > 0
}

// confirmed reports whether this walk refreshed the rows of the object, or met
// two of them. If not, only an earlier command knew of another row.
func (p *plannedIDs) confirmed(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, "")
	return rows.read > 0 || rows.seen() > 1
}

// others is how many other rows have the object, if a later one took it over.
func (p *plannedIDs) others(uid, mark string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rows := p.held(uid, mark); rows.latest > mark {
		return rows.seen() - 1
	}
	return 0
}

type rowConflict uint8

const (
	noConflict rowConflict = iota
	// sharedID is a create that has the row's ID too.
	sharedID
	// twoRowsStay is a second row with the same UID that stays.
	twoRowsStay
	// objectGoes is a planned delete that can take a kept row's object.
	objectGoes
	// laterRowGoes is such a delete of the row that took the object over last. A
	// stopped replacement keeps that row, so this one can be refused.
	laterRowGoes
)

// row records the plan of a row in state that isn't deleted.
func (p *plannedIDs) row(id plannedID, uid, mark string, kept bool) rowConflict {
	p.mu.Lock()
	defer p.mu.Unlock()
	use, rows := p.use(id), p.held(uid, mark)
	use.uid, use.kept, rows.id = uid, kept, id
	rows.kept++
	switch {
	case use.shared():
		return sharedID
	case rows.kept > 1:
		return twoRowsStay
	case rows.known > 0 && rows.known < rows.seen():
		if kept && mark < rows.latest {
			return laterRowGoes
		}
		return objectGoes
	}
	return noConflict
}

// drop records the planned delete of a row. It returns how many other rows must
// have left the object before the delete may remove it. A row that stays never
// leaves it, so the count only has to include every other row. recorded is the
// count from the row's refresh. Terraform plans the delete of a deposed copy
// again while it applies, from the refreshed row and without the others. So for
// a row whose object was taken over, only the recorded count is certain.
func (p *plannedIDs) drop(uid, mark string, recorded int) (leave int, conflict rowConflict) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, mark)
	rows.deleted++
	known := recorded + 1
	if rows.latest == mark {
		known = max(known, rows.seen())
	}
	if rows.known == 0 || known < rows.known {
		rows.known = known
	}
	if rows.kept > 0 && known < rows.seen() {
		conflict = objectGoes
	}
	return max(known, rows.seen()) - 1, conflict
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
)

// deletes decides what the delete of a row does, and counts it. others is how
// many rows have to leave the object first. oldCount says that only an earlier
// command saw them. A deposed copy's delete is planned in the walk that applies
// it, from the row as this command refreshed it, so its count is trusted.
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
func (p *plannedIDs) create(id plannedID, replaced string) (shared, reused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	use := p.use(id)
	if prior, planned := p.rows[replaced]; planned && prior.kept > 0 && replaced != "" {
		prior.kept--
		p.use(prior.id).kept = false
		reused = prior.id == id
	}
	use.creates++
	return use.shared(), reused
}
