package main

import (
	"cmp"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

// goneLimit bounds the wait for a finished case's cluster to disappear. Allow
// for deletes that take more than two hours.
const goneLimit = 6 * time.Hour

// projectUsage is what the platform counts for the project. at is when the
// reading began.
type projectUsage struct {
	at       time.Time
	used     *int64 // nodes on the quota, nil if the platform doesn't say
	shared   bool   // the quota is the organization's, so other projects count too
	clusters []projectCluster
}

type projectCluster struct {
	uid     string
	nodes   int64
	foreign bool // none of the run's creates made it
}

// usageLedger tracks which servers on the quota belong to running cases. Other
// usage can come from finished cases awaiting release or from outside the run.
// New cases wait for capacity. The platform enforces the project limit, and the
// ledger helps the runner avoid requests above it. One goroutine owns the
// ledger.
type usageLedger struct {
	last   *projectUsage
	owners map[string]string // the case that made a cluster, by UID
	// listed counts nodes in the run's clusters at the last reading. missing counts
	// nodes of running cases whose clusters were absent for the first time in that
	// reading.
	listed, missing map[string]int64
	// unclaimed is how many counted nodes no running case accounts for.
	unclaimed int64
	givenBack int64     // nodes cases gave back since the last successful reading
	foreign   int64     // nodes of the project's clusters that the run didn't make
	others    int64     // nodes on a shared quota that must be another project's
	foreignAt time.Time // the last reading that can have had either
	pending   []*pendingRelease
}

// pendingRelease is what a case gave back and the platform may still count. The
// oldest is first in the ledger.
type pendingRelease struct {
	name     string
	maker    string
	uid      string // of a running case's deleted cluster
	nodes    int64
	since    time.Time
	absent   bool      // the last reading didn't have its cluster
	gone     time.Time // the second reading in a row without it
	reported int64     // count last reported while the cluster was absent
}

// stage is 0 once a release's cluster is known to be gone, 1 after the first
// reading without it, and 2 while it's listed.
func (p *pendingRelease) stage() int {
	switch {
	case !p.gone.IsZero():
		return 0
	case p.absent:
		return 1
	}
	return 2
}

// claimant is a running case, the nodes it holds, and the clusters it made.
type claimant struct {
	name  string // no other case has it
	title string // for the report
	nodes int64
	made  []string
}

func (l *usageLedger) giveBack(name, maker string, nodes int64) {
	if nodes > 0 {
		l.givenBack += nodes
		l.pending = append(l.pending, &pendingRelease{name: name, maker: maker, nodes: nodes, since: time.Now()})
	}
}

// own records which case created each cluster and preserves that association
// after the case ends.
func (l *usageLedger) own(maker string, made []string) {
	if l.owners == nil {
		l.owners = map[string]string{}
	}
	for _, uid := range made {
		l.owners[uid] = maker
	}
}

// update records the latest quota usage and identifies cases whose servers no
// longer count. The pool takes the reading and updates the ledger synchronously
// between calls to giveBack, so this reading covers every pending release.
func (l *usageLedger) update(u projectUsage, running []claimant) []string {
	l.last, l.foreign, l.givenBack = &u, 0, 0
	spare := map[string]int64{}
	for _, c := range running {
		l.own(c.name, c.made)
		spare[c.name] = c.nodes
	}
	var claimed int64
	var left []projectCluster // what no running case holds, and isn't foreign
	listed := map[string]int64{}
	for _, c := range u.clusters {
		if c.foreign {
			l.foreign += c.nodes
			l.foreignAt = u.at
			continue
		}
		listed[c.uid] = c.nodes
		nodes := min(c.nodes, spare[l.owners[c.uid]])
		spare[l.owners[c.uid]] -= nodes
		claimed += nodes
		if c.nodes > nodes {
			left = append(left, c)
		}
	}
	l.unclaimed = max(0, *u.used-claimed)
	l.noteDeleted(listed, running)
	l.noteGone(left)
	names := l.confirm()
	l.noteOthers(spare)
	return names
}

// late is how many nodes only a release or another project can explain.
func (l *usageLedger) late() int64 {
	late := l.unclaimed - l.foreign
	for _, nodes := range l.missing {
		late -= nodes // the next reading makes it a release
	}
	return late
}

// noteOthers estimates usage by other projects on a shared quota. Their
// clusters aren't visible here. Usage that neither running cases nor pending
// releases account for is a lower bound. A case's own server can temporarily
// account for the same node, so retain the previous estimate while it's still
// plausible.
func (l *usageLedger) noteOthers(spare map[string]int64) {
	if !l.last.shared {
		l.others = 0
		return
	}
	late := max(0, l.late())
	sure := late
	for _, nodes := range spare {
		sure -= nodes
	}
	if sure > 0 { // at least one of them may be another project's
		l.foreignAt = l.last.at
	}
	for _, p := range l.pending {
		sure -= p.nodes
	}
	l.others = min(max(l.others, sure), late)
}

// disown stops attributing shared quota usage to a deleted cluster after the
// release timeout. Another project could account for that usage, so it doesn't
// prove cleanup failed. Cases still wait for capacity.
func (l *usageLedger) disown() (disowned []*pendingRelease) {
	l.pending = slices.DeleteFunc(l.pending, func(p *pendingRelease) bool {
		if !l.last.shared || p.gone.IsZero() || l.last.at.Sub(p.gone) < hardwareturn.ReleaseLimit {
			return false
		}
		disowned = append(disowned, p)
		return true
	})
	return disowned
}

// noteDeleted records a pending release when two consecutive readings omit a
// running case's cluster. The case can create another cluster while the first
// still counts against quota. Tracking each release separately avoids
// attributing that usage to a different case.
func (l *usageLedger) noteDeleted(listed map[string]int64, running []claimant) {
	l.pending = slices.DeleteFunc(l.pending, func(p *pendingRelease) bool { return p.uid != "" && listed[p.uid] > 0 })
	owner := func(uid string) int {
		return slices.IndexFunc(running, func(c claimant) bool { return c.name == l.owners[uid] })
	}
	for uid, nodes := range l.missing {
		if i := owner(uid); i >= 0 && listed[uid] == 0 {
			l.pending = append(l.pending, &pendingRelease{uid: uid, name: running[i].title, maker: running[i].name,
				nodes: nodes, since: l.last.at, absent: true, gone: l.last.at})
		}
	}
	l.missing = map[string]int64{}
	for uid, nodes := range l.listed {
		if listed[uid] == 0 && nodes > 0 && owner(uid) >= 0 {
			l.missing[uid] = nodes
		}
	}
	l.listed = listed
}

// noteGone starts the clock of the releases whose cluster two readings in a row
// don't list. One list can miss a cluster that is still being deleted, so a
// cluster that shows up again sets the clock back.
func (l *usageLedger) noteGone(left []projectCluster) {
	for _, p := range l.pending {
		listed := slices.ContainsFunc(left, func(c projectCluster) bool {
			return l.owners[c.uid] == p.maker || l.owners[c.uid] == ""
		})
		switch {
		case listed:
			p.absent, p.gone, p.reported = false, time.Time{}, 0
		case !p.absent:
			p.absent = true
		case p.gone.IsZero():
			p.gone = l.last.at
		}
	}
}

// confirm removes pending releases as quota usage falls. The platform doesn't
// identify the released servers. Process releases in order of cluster absence,
// longest first. Handle clusters still listed last. This gives unresolved
// releases the latest plausible start time.
func (l *usageLedger) confirm() (names []string) {
	over := -max(0, l.late()-l.others)
	due := slices.Clone(l.pending)
	for _, p := range due {
		over += p.nodes
	}
	slices.SortStableFunc(due, func(a, b *pendingRelease) int {
		return cmp.Or(cmp.Compare(a.stage(), b.stage()), a.gone.Compare(b.gone))
	})
	for _, p := range due {
		drop := max(0, min(over, p.nodes))
		p.nodes, over = p.nodes-drop, over-drop
		if p.nodes == 0 {
			names = append(names, p.name)
		}
	}
	l.pending = slices.DeleteFunc(l.pending, func(p *pendingRelease) bool { return p.nodes == 0 })
	return names
}

// held is how many nodes count although no running case holds them. The last
// reading still gave a later release's servers to its case.
func (l *usageLedger) held() int64 { return l.unclaimed + l.givenBack }

// overdue returns the first release still counted past its deadline at the last
// reading and reports whether the cluster is gone. A gap in readings doesn't
// establish a delay.
func (l *usageLedger) overdue() (p *pendingRelease, gone bool) {
	for _, p := range l.pending {
		switch {
		case l.last == nil:
		case !p.gone.IsZero() && l.last.at.Sub(p.gone) >= hardwareturn.ReleaseLimit:
			return p, true
		case p.gone.IsZero() && l.last.at.Sub(p.since) >= goneLimit:
			return p, false
		}
	}
	return nil, false
}
