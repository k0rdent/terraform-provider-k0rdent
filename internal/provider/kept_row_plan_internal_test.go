package provider

import (
	"testing"
	"testing/synctest"
	"time"
)

// An update is only for a row that's the latest of its object, if the plan
// deletes an older one whose refresh didn't meet it. Nothing else waits.
func TestHiddenRows(t *testing.T) {
	t.Parallel()
	at := plannedID{kind: networkResourceSuffix, id: "x"}
	const uid, latest = "uid-x", "2"
	keep := func(p *plannedIDs) { p.row(at, uid, latest, true) }
	for name, tc := range map[string]struct {
		rows func(p *plannedIDs)
		mark string
		want bool
		wait time.Duration
	}{
		"one row": {mark: latest, rows: func(p *plannedIDs) {
			p.read(uid, latest)
			keep(p)
		}},
		"one row that took nothing over": {rows: func(p *plannedIDs) {
			p.read(uid, "")
			p.row(at, uid, "", true)
		}},
		"an old copy of another object": {mark: latest, rows: func(p *plannedIDs) {
			p.read("uid-other", "")
			p.drop("uid-other", "", 0)
			p.read(uid, latest)
			keep(p)
		}},
		"an old copy that knows": {mark: latest, rows: func(p *plannedIDs) {
			p.read(uid, latest)
			p.read(uid, "")
			p.others(uid, "")
			p.drop(uid, "", 1)
			keep(p)
		}},
		"an old copy that can't know": {mark: latest, want: true, rows: func(p *plannedIDs) {
			p.read(uid, "")
			p.others(uid, "")
			p.drop(uid, "", 0)
			p.read(uid, latest)
			keep(p)
		}},
		"two old copies, one of them knows": {mark: latest, want: true, rows: func(p *plannedIDs) {
			p.read(uid, "")
			p.others(uid, "")
			p.read(uid, latest)
			p.read(uid, "1")
			p.others(uid, "1")
			p.drop(uid, "1", 2)
			p.drop(uid, "", 0)
			keep(p)
		}},
		"an old row that stays": {mark: latest, rows: func(p *plannedIDs) {
			p.read(uid, "")
			p.others(uid, "")
			p.row(at, uid, "", true)
			p.read(uid, latest)
			keep(p)
		}},
		"the old row itself": {rows: func(p *plannedIDs) {
			p.read(uid, latest)
			p.read(uid, "")
			p.row(at, uid, "", true)
		}},
		"a delete that comes later": {mark: latest, want: true, wait: time.Second, rows: func(p *plannedIDs) {
			p.read(uid, "")
			p.others(uid, "")
			p.read(uid, latest)
			keep(p)
			time.AfterFunc(time.Second, func() { p.drop(uid, "", 0) })
		}},
		"a tainted old row, whose plan names no row": {mark: latest, wait: plansSettle, rows: func(p *plannedIDs) {
			p.read(uid, "")
			p.others(uid, "")
			p.read(uid, latest)
			keep(p)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var plans plannedIDs
				tc.rows(&plans)
				began := time.Now()
				if got := plans.hidden(t.Context(), uid, tc.mark); got != tc.want {
					t.Errorf("hidden is %t, want %t", got, tc.want)
				}
				if waited := time.Since(began); waited != tc.wait {
					t.Errorf("it waited %v, want %v", waited, tc.wait)
				}
			})
		})
	}
}
