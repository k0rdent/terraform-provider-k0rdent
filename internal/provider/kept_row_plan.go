package provider

import "context"

// A stopped create_before_destroy replacement can leave two rows for one object:
// the one that took it over, and the old one as a deposed copy. Terraform can
// refresh the copy before the provider sees the other row. In the apply it plans
// the copy's delete again, from that refresh alone, and calls the provider for
// the kept row only if that row changes. The delete would then know of no other
// row and remove the object. If the kept row does change, Terraform plans it in
// the apply before it deletes its deposed copies, whatever the parallelism.

type showsItselfKey struct{}

// showsItself asks for an update of this row in the plan if an older row of its
// object may not know of it.
func (p *plannedIDs) showsItself(ctx context.Context, uid, mark string) {
	if shows, ok := ctx.Value(showsItselfKey{}).(*bool); ok && p.hidden(ctx, uid, mark) {
		*shows = true
	}
}

// hidden reports whether this plan deletes a row of the object that may not
// know of the row that stays. If a refreshed row has no plan yet, it waits for
// that. Two rows that both stay need nothing.
func (p *plannedIDs) hidden(ctx context.Context, uid, mark string) bool {
	limit, cancel := context.WithTimeout(ctx, plansSettle)
	defer cancel()
	for {
		hidden, changed := p.hiddenNow(uid, mark)
		if changed == nil {
			return hidden
		}
		select {
		case <-changed:
		case <-limit.Done():
			return false
		}
	}
}

func (p *plannedIDs) hiddenNow(uid, mark string) (hidden bool, changed <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.held(uid, mark)
	// When both rows have marks, clocks can reverse their order. The count of
	// rows told about the greater mark then says nothing about the deposed copy.
	if mark == "" || !rows.twoMarks && (mark != rows.latest || rows.seen()-1 <= rows.told) {
		return false, nil
	}
	if rows.deleted > 0 || rows.read <= rows.kept {
		return rows.deleted > 0, nil
	}
	if p.planned == nil {
		p.planned = make(chan struct{})
	}
	return false, p.planned
}
