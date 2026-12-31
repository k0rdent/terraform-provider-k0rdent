package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

// deskPoll is how often the runner looks at what running cases ask for.
const deskPoll = 10 * time.Second

// deskLimit is how long the runner tries to read or answer what a case asks for.
const deskLimit = 5 * time.Minute

// serverWait is how long a start or a growth waits for free servers that no case
// of the run holds.
const serverWait = hardwareturn.ServerWait

// activeCase is a running case and the nodes it holds now.
type activeCase struct {
	pooledCase
	holds   int64
	request *hardwareturn.Request // growth that waits for servers
	short   time.Time             // since when the landscape alone keeps it waiting

	started    time.Time
	cancel     context.CancelFunc
	gateless   time.Time // since when its gate can't be read
	unread     time.Time // since when its open request can't be read
	unanswered time.Time // since when its request can't be answered
	broken     error     // why the runner stopped it
}

// most is what a case holds at its peak.
func (c hardwareCase) most() int64 { return max(c.nodes, c.peak) }

// clusters are the UIDs of the clusters that a case made so far.
func (c hardwareCase) clusters() ([]string, error) {
	if c.made == nil {
		return nil, nil
	}
	return c.made()
}

// open reports whether the gate permits a case to start. Cases that need no
// servers and cases in the step that controls the gate can pass this check even
// when the gate is closed.
func (p *hardwarePool) open(c pooledCase) bool {
	return len(p.gates) == 0 || c.most() == 0 || c.step.Step == p.gates[0]
}

// mayStart keeps servers for the gates, and for a case that waits to grow.
func (p *hardwarePool) mayStart(c pooledCase, growing bool) bool {
	if c.runsLast && slices.ContainsFunc(p.waiting, func(w pooledCase) bool { return !w.runsLast }) {
		return false
	}
	stopping := slices.ContainsFunc(p.active, func(a *activeCase) bool { return a.broken != nil })
	return p.open(c) && !stopping && (!growing || c.most() == 0) && !p.outranked(c)
}

type peakNeed struct {
	hardwareCase
	holds int64
}

func (n peakNeed) canReachPeak(left int64, free machineCounts) bool {
	more := n.most() - n.holds
	if more > left {
		return false
	}
	return more <= 0 || free.fits(n.growth)
}

// canFinish checks whether the cases can reach their peaks in some order.
// Each case that can finish gives its machines back to the remaining cases.
func (p *hardwarePool) canFinish(next pooledCase) bool {
	needs := []peakNeed{{next.hardwareCase, next.nodes}}
	left := p.limit - next.nodes
	free := maps.Clone(p.available)
	for kind := range free {
		free[kind] -= next.machines[kind]
	}
	for _, c := range p.active {
		needs = append(needs, peakNeed{c.hardwareCase, c.holds})
		left -= c.holds
	}
	for len(needs) > 0 {
		i := slices.IndexFunc(needs, func(n peakNeed) bool { return n.canReachPeak(left, free) })
		if i < 0 {
			return false
		}
		n := needs[i]
		left += n.holds
		for kind := range free {
			free[kind] += n.machines[kind]
			if n.holds > n.nodes {
				free[kind] += n.growth[kind]
			}
		}
		needs = slices.Delete(needs, i, i+1)
	}
	return true
}

// retire forgets a finished case and returns its last state.
func (p *hardwarePool) retire(c pooledCase) *activeCase {
	i := slices.IndexFunc(p.active, func(a *activeCase) bool { return a.place == c.place })
	ended := p.active[i]
	ended.cancel()
	p.active = slices.Delete(p.active, i, i+1)
	return ended
}

// readDesks takes what the running cases ask for. A case that shrank gives its
// servers back like one that ended.
func (p *hardwarePool) readDesks() {
	for _, c := range p.active {
		if c.desk == nil || c.broken != nil {
			continue
		}
		p.readGate(c)
		request, err := c.desk.Next()
		if err != nil {
			p.deskFailed(c, &c.unread, err)
			continue
		}
		c.unread = time.Time{}
		switch {
		case request == nil:
		case request.Peak:
			c.request = request
		default:
			back := c.holds - c.nodes
			c.request, c.short, c.holds = nil, time.Time{}, c.nodes
			p.ledger.giveBack(c.name, c.maker(), back)
			fmt.Fprintf(p.report, "%s gave %d nodes back.\n", c.name, back)
		}
	}
}

// readGate opens all gates when a case in the first gating step reports
// success. If the runner can't read the file, other cases wait for the whole
// step to pass. The reporting case can continue without the file.
func (p *hardwarePool) readGate(c *activeCase) {
	if len(p.gates) == 0 || c.step.Step != p.gates[0] {
		return
	}
	passed, err := c.desk.GatePassed()
	switch {
	case err == nil:
		c.gateless = time.Time{}
	case c.gateless.IsZero():
		c.gateless = time.Now()
		fmt.Fprintf(p.report, "Can't read whether %s passed its gate. The other cases wait until it can be read, or until %s ends: %v\n", c.name, c.name, err)
	}
	if passed {
		fmt.Fprintf(p.report, "%s passed its gate. The other cases may start.\n", c.name)
		p.openGates(nil)
	}
}

// growWaiting grants pending growth requests as capacity allows and reports
// whether any are still waiting. It grants none after the run stops.
func (p *hardwarePool) growWaiting(ctx context.Context) bool {
	for _, c := range p.active {
		if c.request == nil {
			continue
		}
		if p.stopped != nil || p.waitedTooLong() != nil {
			p.refuse(c, "The run stops")
			continue
		}
		if ctx.Err() != nil {
			continue
		}
		if !time.Now().Before(p.recheck) {
			p.recheck = time.Now().Add(capacityRecheck)
			p.spare = p.observe(ctx)
		}
		more := c.most() - c.holds
		if p.unknown() || more > p.spare || !p.available.fits(c.growth) || p.inUse()+more > p.limit {
			p.giveUp(c, more)
			continue
		}
		if err := c.desk.Grant(*c.request); err != nil {
			p.deskFailed(c, &c.unanswered, err)
			continue
		}
		p.available.reserve(c.growth)
		p.spare, c.holds, p.changed = p.spare-more, c.most(), time.Now()
		c.answered()
		fmt.Fprintf(p.report, "%s grows by %d nodes, and %d of %d are now in use.\n", c.name, more, p.inUse(), p.limit)
	}
	return slices.ContainsFunc(p.active, func(c *activeCase) bool { return c.request != nil })
}

// answered clears the pending request and resets its timers.
func (c *activeCase) answered() { c.request, c.short, c.unanswered = nil, time.Time{}, time.Time{} }

// giveUp refuses a growth that the landscape has kept waiting for serverWait.
// The time that the run's own servers fill the limit doesn't count, whether a
// case still holds them or they're being released. A server that somebody else
// has in the project does count.
func (p *hardwarePool) giveUp(c *activeCase, more int64) {
	var others int64 // what cases that will end without asking for more hold
	for _, other := range p.active {
		if other != c && other.request == nil {
			others += other.holds
		}
	}
	switch {
	case p.unknown() || len(p.ledger.pending) > 0 || p.holds()+more > p.limit || others >= more:
		c.short = time.Time{}
	case c.short.IsZero():
		c.short = time.Now()
	case time.Since(c.short) >= serverWait:
		p.refuse(c, fmt.Sprintf("The landscape had no %d free nodes for %s", more, serverWait))
		return
	}
	c.unanswered = time.Time{} // it has no answer to write yet
}

func (p *hardwarePool) refuse(c *activeCase, why string) {
	if err := c.desk.Refuse(*c.request); err != nil {
		p.deskFailed(c, &c.unanswered, err)
		return
	}
	c.answered()
	fmt.Fprintf(p.report, "%s doesn't grow. %s.\n", c.name, why)
}

// deskFailed notes that a case's desk can't be used, and stops the case once
// that has gone on for deskLimit. Its child would wait forever for an answer. The
// child is interrupted, so its cluster is left to the sweep.
func (p *hardwarePool) deskFailed(c *activeCase, since *time.Time, err error) {
	if since.IsZero() {
		*since = time.Now()
		fmt.Fprintf(p.report, "Can't use the files for %s's server requests, trying for %s: %v\n", c.name, deskLimit, err)
	}
	if time.Since(*since) < deskLimit {
		return
	}
	c.broken = fmt.Errorf("%w: %s was stopped, because its server requests couldn't be read or answered for %s: %w",
		errHardwareLeftover, c.name, deskLimit, err)
	c.request = nil
	c.cancel()
	fmt.Fprintf(p.report, "Stopping %s.\n", c.name)
}

// closeGate removes the finished step from the gate list. A pass opens all
// gates. If the result is unproven, the next step controls admission.
func (p *hardwarePool) closeGate(step *pooledStep, passed bool) {
	switch {
	case len(p.gates) == 0 || step.Step != p.gates[0]:
	case passed:
		p.openGates(nil)
	case p.stopped == nil:
		p.openGates(p.gates[1:])
	}
}

// openGates leaves the gates in left, and puts the cases that may start now in
// their order.
func (p *hardwarePool) openGates(left []string) {
	p.gates = left
	slices.SortFunc(p.waiting, p.before)
}
