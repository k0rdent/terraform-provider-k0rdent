package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

var errUsageUnknown = errors.New("the project's quota or the free servers can't be read, so the servers in use aren't known")

// outage is a stretch in which every reading of one kind failed. The quota and
// its usage, and the free servers, each have one, with the same limit. It's the
// same whether cases run or the run waits for its next one.
type outage struct {
	since, last time.Time
	over        error // why, once it has lasted too long
}

// fail records a failed read starting at began and reports whether it starts a
// new outage. A long gap between reads resets the outage timer because the
// failure may not have been continuous.
func (o *outage) fail(began time.Time, err error) (first bool) {
	if o.since.IsZero() || began.Sub(o.last) > 5*capacityRecheck {
		*o, first = outage{since: began}, true
	}
	o.last = time.Now()
	if o.last.Sub(o.since) >= hardwareturn.OutageLimit {
		o.over = fmt.Errorf("%w for %s: %w", errUsageUnknown, hardwareturn.OutageLimit, err)
	}
	return first
}

// inUse is what counts against the run's limit: what its cases hold, and what
// the platform counts beyond that.
func (p *hardwarePool) inUse() int64 { return p.holds() + p.ledger.held() }

func (p *hardwarePool) holds() (nodes int64) {
	for _, c := range p.active {
		nodes += c.holds
	}
	return nodes
}

// readUsage updates the ledger and reports success. A response without usage
// counts as a failed read.
func (p *hardwarePool) readUsage(ctx context.Context) bool {
	began := time.Now()
	p.usageDue = began.Add(capacityRecheck)
	u, err := p.runner.usage(ctx)
	if err == nil && u.used == nil {
		err = errNoUsage
	}
	var running []claimant
	for _, c := range p.active {
		made, madeErr := c.clusters()
		err = errors.Join(err, madeErr)
		running = append(running, claimant{c.maker(), c.name, c.holds, made})
	}
	if err != nil {
		p.unread(&p.blind, began, err)
		return false
	}
	p.recovered(&p.blind, "quota")
	for _, name := range p.ledger.update(u, running) {
		fmt.Fprintf(p.report, "The project no longer counts the servers of %s.\n", name)
	}
	p.reportPending(u.shared)
	for _, late := range p.ledger.disown() {
		fmt.Fprintf(p.report, "The organization's quota may still count %d nodes of %s, %s after its cluster was gone. Another project's servers look the same, so cases only wait for the room.\n",
			late.nodes, late.name, hardwareturn.ReleaseLimit)
	}
	if foreign := p.ledger.foreign; foreign != p.foreign {
		p.foreign = foreign
		fmt.Fprintf(p.report, "The project has %d nodes in clusters that this run didn't make. Cases wait for what they take of the quota.\n", foreign)
	}
	if others := p.ledger.others; others != p.others {
		p.others = others
		fmt.Fprintf(p.report, "The organization's quota counts %d nodes of other projects. Cases wait for what they take of it.\n", others)
	}
	return true
}

// reportPending explains the quota lag after a cluster disappears from the list.
func (p *hardwarePool) reportPending(shared bool) {
	for _, r := range p.ledger.pending {
		if !r.absent || r.reported == r.nodes {
			continue
		}
		node := "nodes"
		if r.nodes == 1 {
			node = "node"
		}
		belongs := "of"
		if shared {
			belongs = "that may belong to"
		}
		fmt.Fprintf(p.report, "Waiting for servers. The quota still counts %d %s %s %s.\n", r.nodes, node, belongs, r.name)
		r.reported = r.nodes
	}
}

func (p *hardwarePool) recovered(o *outage, reading string) {
	if !o.since.IsZero() {
		fmt.Fprintf(p.report, "The %s reading recovered.\n", reading)
		*o = outage{}
	}
}

// unread notes a failed reading. Nothing with servers starts after it.
func (p *hardwarePool) unread(o *outage, began time.Time, err error) {
	if beyondRepair(err) {
		p.fatal = err
		return
	}
	if o.fail(began, err) {
		fmt.Fprintf(p.report, "Nothing with servers starts until this can be read: %v\n", err)
	}
}

// beyondRepair is an error that says more than that a reading failed: the quota
// no longer caps the project, or a setting is wrong.
func beyondRepair(err error) bool {
	var setting settingsError
	return errors.As(err, &setting) || errors.Is(err, errQuotaCap)
}

// maker tells a case from another one with the same name.
func (c *activeCase) maker() string { return fmt.Sprintf("%d %s", c.place, c.name) }

// follow samples usage every minute while cases hold servers. It stops the run
// if a release takes too long or the platform stops enforcing the cap.
func (p *hardwarePool) follow(ctx context.Context) {
	if p.running > 0 && p.stopped == nil && ctx.Err() == nil && p.watches() && !time.Now().Before(p.usageDue) {
		p.readUsage(ctx)
	}
	switch {
	case p.stopped != nil:
	case p.fatal != nil:
		p.stopped = p.fatal
	case p.running > 0 && ctx.Err() == nil && len(p.waiting)+len(p.ledger.pending) > 0:
		p.stopped = p.waitedTooLong()
	}
}

// unknown is whether the last reading failed.
func (p *hardwarePool) unknown() bool { return !p.blind.since.IsZero() || !p.dark.since.IsZero() }

func (p *hardwarePool) watches() bool {
	return len(p.ledger.pending) > 0 || slices.ContainsFunc(p.active, func(c *activeCase) bool { return c.most() > 0 })
}

// waitedTooLong is why the run can't tell any more which servers it holds.
func (p *hardwarePool) waitedTooLong() error {
	if over := errors.Join(p.fatal, p.blind.over, p.dark.over); over != nil {
		return over
	}
	switch late, gone := p.ledger.overdue(); {
	case late == nil:
		return nil
	case gone:
		return fmt.Errorf("%w: the project still counts %d nodes of %s, %s after its cluster was gone", errHardwareLeftover, late.nodes, late.name, hardwareturn.ReleaseLimit)
	default:
		return fmt.Errorf("%w: a cluster of %s is still there %s after the case ended", errHardwareLeftover, late.name, goneLimit)
	}
}

// nextLook is when the pool has to read something again, if at all.
func (p *hardwarePool) nextLook(short bool) (at time.Time) {
	if short {
		at = p.recheck
	}
	if p.stopped == nil && p.watches() && (at.IsZero() || p.usageDue.Before(at)) {
		at = p.usageDue
	}
	return at
}
