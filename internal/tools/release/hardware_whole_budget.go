package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// A case that needs the entire budget is the first to become impossible when the
// platform loses a server. Such cases run right after the gate, alone among the
// cases with servers, and the smaller ones follow.

// whole is whether a case needs every server that the run may hold.
func (p *hardwarePool) whole(c hardwareCase) bool { return p.limit > 0 && c.most() >= p.limit }

// outranked keeps a smaller case from taking servers that a whole-budget case
// waits for or grows into. Cases without servers may always run.
func (p *hardwarePool) outranked(c pooledCase) bool {
	if c.most() == 0 || p.whole(c.hardwareCase) && !c.aside {
		return false
	}
	return slices.ContainsFunc(p.waiting, func(w pooledCase) bool { return !w.runsLast && p.whole(w.hardwareCase) && !w.aside && p.open(w) }) ||
		slices.ContainsFunc(p.active, func(a *activeCase) bool { return p.whole(a.hardwareCase) })
}

// runsOn is whether a case can start on the free servers although a declared one is
// missing. The early deletes run in a pool of their own, and wait for all of them.
func (p *hardwarePool) runsOn(free int64, c pooledCase) bool {
	return p.keepGoing && p.dark.since.IsZero() && free >= c.most() && p.available.fits(c.growth)
}

// setAside puts the cases that need more than the free servers behind those that
// fit, once the first of them has waited for its full time. They get that time
// again at the end. It reports whether any case fits.
func (p *hardwarePool) setAside(free int64) bool {
	fits := func(c pooledCase) bool {
		return !c.runsLast && c.most() > 0 && c.most() <= free && !c.aside && p.open(c)
	}
	if p.waiting[0].aside || p.waiting[0].most() <= free || !slices.ContainsFunc(p.waiting, fits) {
		return false
	}
	var names []string
	for i := range p.waiting {
		if c := &p.waiting[i]; !c.runsLast && c.most() > free {
			c.aside, c.refused = true, time.Time{}
			names = append(names, c.name)
		}
	}
	slices.SortFunc(p.waiting, p.before)
	fmt.Fprintf(p.report, "%s need more servers than the %d that are free after %s. The smaller cases run now, and these wait again at the end.\n",
		strings.Join(names, ", "), free, serverWait)
	return true
}

// takeBack ends the wait of the cases set aside, once no server is missing. No
// smaller case starts from then on, so they get their turn. The waiting cases
// are sorted when nothing runs.
func (p *hardwarePool) takeBack() {
	for i := range p.waiting {
		p.waiting[i].aside = false
	}
}

// printOrder says once in which order the cases will ask for servers.
func (p *hardwarePool) printOrder() {
	if p.printed || len(p.gates) == 0 {
		return
	}
	p.printed = true
	behind := hardwarePool{limit: p.limit}
	order := slices.Clone(p.waiting)
	slices.SortFunc(order, func(a, b pooledCase) int {
		if first := p.open(a) && a.most() > 0; first != (p.open(b) && b.most() > 0) {
			if first {
				return -1
			}
			return 1
		}
		return behind.before(a, b)
	})
	var names []string
	for _, c := range order {
		if c.most() > 0 {
			names = append(names, fmt.Sprintf("%s (%d)", c.name, c.most()))
		}
	}
	fmt.Fprintf(p.report, "Planned order on %d servers: %s. Smaller cases share the servers. The early deletes come last.\n", p.limit, strings.Join(names, ", "))
}
