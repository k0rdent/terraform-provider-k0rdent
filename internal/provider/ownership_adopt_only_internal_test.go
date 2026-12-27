package provider

// adopts runs an `adopt_only` apply, which sends nothing and doesn't fail.
func (w *ownedWorld) holds(uid string) {
	w.t.Helper()
	if w.row == nil || w.row.tainted || w.boundTo(w.row) != uid {
		w.t.Fatalf("want an untainted row for %s, got %+v", uid, w.row)
	}
	w.keeps(uid)
}

func (w *ownedWorld) tornDown(done coreRun) {
	w.t.Helper()
	if done.failed() || done.row != nil || done.deposed != nil || w.liveUID() != "" || w.sent() != coreDelete {
		w.t.Errorf("the destroy sent %q and ended with %+v", w.sent(), done)
	}
}

// A changed `id` or `project` names another cluster. Letting the old row go
// would lose the only record of its cluster, so the apply changes nothing. A
// destroy doesn't care about the new name.
