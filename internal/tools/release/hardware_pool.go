package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

// While cases wait, sample the landscape even when the budget is full.
const capacityRecheck = time.Minute

const (
	proofSkipped        = "skipped"
	skippedAfterFailure = "earlier step failed"
	skippedAfterStop    = "the run was stopped"
)

// hardwareCase is one test of a step. It holds its nodes from its start until
// its cluster is deleted.
type hardwareCase struct {
	name             string
	nodes            int64
	machines, growth machineCounts
	// peak is what the case holds after it asked for more, if it's above nodes.
	peak int64
	// desk is where a running case asks for the servers up to its peak, and
	// says that its step's gate has passed.
	desk *hardwareturn.Desk
	// made lists the UIDs of the clusters that the case created so far.
	made func() ([]string, error)
	// cluster is a fixed cluster name, if the case uses one. Two cases with the
	// same one never overlap.
	cluster string
	// run returns a note for the report when the case passed with an exception.
	run func(context.Context) (string, error)
}

// hardwareRunner is what the schedule needs from the landscape.
type hardwareRunner interface {
	// cases lists what a step still has to run.
	cases(ctx context.Context, step releaseStep) ([]hardwareCase, error)
	// capacity reads what the run may use. busy says that the run holds servers
	// now, so fewer than the declared count are free.
	capacity(ctx context.Context, busy bool) (hardwareCapacity, error)
	// usage reads which servers the platform counts for the project.
	usage(ctx context.Context) (projectUsage, error)
	// passed saves a passed case, so a resumed step doesn't repeat it.
	passed(step releaseStep, name string) error
	sweep(ctx context.Context, step releaseStep) error
}

// hardwarePool runs the cases of its steps side by side while their servers fit
// the budget. After a failure it starts nothing more unless keepGoing is set, and
// the cases in flight finish and delete their clusters. One goroutine owns all
// of its state.
type hardwarePool struct {
	runner   hardwareRunner
	journal  hardwareJournal
	report   io.Writer
	passNote string

	steps     []*pooledStep
	waiting   []pooledCase
	clusters  map[string]bool
	ledger    *usageLedger
	usageDue  time.Time       // when the usage is looked at again
	blind     outage          // of the quota and its usage
	dark      outage          // of the free servers
	foreign   int64           // the nodes last reported as somebody else's
	others    int64           // and as other projects'
	fatal     error           // a reading that no later one can mend
	named     *pendingRelease // the release last reported as waited for
	available machineCounts
	poolCount int
	recheck   time.Time
	limit     int64
	running   int
	results   chan pooledResult
	stopped   error
	unproven  []releaseStep
	// gates are the steps that decide, one after the other, whether a case that
	// needs a server may start. Once one has passed its gate, all are open.
	gates  []string
	active []*activeCase
	spare  int64 // what the last reading left for a case that grows
	// keepGoing starts the other cases after one past the gates failed.
	keepGoing bool
	failed    error
}

type pooledStep struct {
	releaseStep
	left     int
	running  int
	many     bool
	recorded bool
	started  time.Time
	note     string
	err      error
}

type pooledCase struct {
	hardwareCase
	step    *pooledStep
	place   int
	refused time.Time // since when somebody else's server keeps it out
}

type pooledResult struct {
	pooledCase
	note string
	err  error
}

func (p *hardwarePool) run(ctx context.Context, steps []releaseStep) {
	p.clusters, p.results = map[string]bool{}, make(chan pooledResult)
	if driver, ok := p.runner.(*hardwareReleaseDriver); ok {
		driver.catalog = nil
		driver.measured = nil
	}
	for _, step := range steps {
		p.plan(ctx, step)
	}
	if p.ledger == nil {
		p.ledger = &usageLedger{}
	}
	for {
		p.follow(ctx)
		growing := p.growWaiting(ctx)
		short := p.start(ctx, growing) || growing
		if p.running == 0 {
			break
		}
		p.wait(ctx, short)
	}
	reason := skippedAfterFailure
	if p.stopped == nil && ctx.Err() != nil {
		p.stopped, reason = ctx.Err(), skippedAfterStop
	}
	for _, step := range p.steps {
		if !step.recorded {
			p.record(step, releaseProofRow{releaseStep: step.releaseStep, Status: proofSkipped, Reason: reason})
		}
	}
}

// plan checks each step's requirements before starting the pool so the runner
// detects unschedulable steps before reserving servers.
func (p *hardwarePool) plan(ctx context.Context, step releaseStep) {
	planned := &pooledStep{releaseStep: step}
	p.steps = append(p.steps, planned)
	if p.stopped != nil {
		return
	}
	var cases []hardwareCase
	err := ctx.Err()
	if err == nil {
		cases, err = p.runner.cases(ctx, step)
	}
	if err != nil {
		p.fail(planned, err)
	}
	planned.left, planned.many = len(cases), len(cases) > 1
	for _, c := range cases {
		p.waiting = append(p.waiting, pooledCase{hardwareCase: c, step: planned, place: len(p.waiting)})
	}
	p.settle(planned)
}

// start shares one reading among all waiting cases. Reserve each admission
// against that reading even if its servers won't be occupied for a while.
func (p *hardwarePool) start(ctx context.Context, growing bool) (recheck bool) {
	var free int64
	for i := 0; i < len(p.waiting) && p.stopped == nil && ctx.Err() == nil; {
		var err error
		if p.running == 0 {
			i, err = 0, p.measure(ctx)
		} else if fits, short, fatal := p.reserveBeside(ctx, p.waiting[i], growing, &free); !fits {
			if fatal != nil {
				break
			}
			recheck = recheck || short
			i++
			continue
		}
		if p.collectReady(ctx) || ctx.Err() != nil {
			i, free = 0, 0
			continue
		}
		p.startNext(ctx, i, err)
	}
	return recheck && p.stopped == nil && ctx.Err() == nil
}

// reserveBeside takes the next case's servers from the free ones when it fits
// beside the running cases. short says it waits only for servers.
func (p *hardwarePool) reserveBeside(ctx context.Context, next pooledCase, growing bool, free *int64) (fits, short bool, err error) {
	if !p.mayStart(next, growing) {
		return false, false, nil
	}
	if !time.Now().Before(p.recheck) {
		p.recheck = time.Now().Add(capacityRecheck)
		*free, p.spare = p.observe(ctx), 0
		if p.fatal != nil {
			return false, false, p.fatal
		}
	}
	fits, short = p.fitsBeside(*free, next)
	if fits {
		*free -= next.nodes
	}
	return fits, short, nil
}

func (p *hardwarePool) startNext(ctx context.Context, i int, err error) {
	next := p.waiting[i]
	p.waiting = slices.Delete(p.waiting, i, i+1)
	if err != nil {
		p.fail(next.step, err)
		p.settle(next.step)
		return
	}
	p.begin(ctx, next)
}

// A capacity read can outlast a case. Consume completed results before
// acting on the measurement, even when the next case needs no nodes.
func (p *hardwarePool) collectReady(ctx context.Context) bool {
	select {
	case result := <-p.results:
		p.finish(ctx, result)
		return true
	default:
		return false
	}
}

// measure waits until the next case fits an idle landscape. Its limit only runs
// while everything can be read and nothing of the run's own is being released.
// The largest case goes first, so a smaller one that fits already waits with it
// for a slow release.
func (p *hardwarePool) measure(ctx context.Context) error {
	var short time.Time
	for attempt := 0; ; attempt++ {
		// Planning can cache the initial measurement. During polling, a fresh reading
		// from an idle landscape also counts for this interval.
		if !p.recheck.IsZero() || attempt > 0 {
			p.recheck = time.Now().Add(capacityRecheck)
		}
		ready, err := p.measureIdle(ctx)
		if err != nil || ready {
			return err
		}
		next := p.waiting[0]
		if late := p.waitedTooLong(); late != nil {
			return late
		}
		p.reportWait(next.name, attempt)
		if len(p.ledger.pending) > 0 || p.unknown() {
			short = time.Time{}
		} else if short.IsZero() {
			short = time.Now()
		}
		left := capacityRecheck
		if !short.IsZero() {
			left = serverWait - time.Since(short)
		}
		if left <= 0 {
			return p.neverFree(next.name)
		}
		if err := pause(ctx, min(capacityRecheck, left)); err != nil {
			return err
		}
	}
}

// measureIdle checks whether the largest waiting case can start on this reading.
func (p *hardwarePool) measureIdle(ctx context.Context) (bool, error) {
	known := p.readUsage(ctx)
	c, enough, err := p.readFree(ctx)
	if err != nil {
		return false, err
	}
	slices.SortFunc(p.waiting, p.before)
	next := p.waiting[0]
	if p.dark.since.IsZero() {
		if peak := c.checkPeak(next.name, next.most()); peak != nil {
			return false, peak
		}
	}
	return enough && p.free(c) >= next.nodes && p.available.fits(next.machines) && (next.nodes == 0 || known && p.inUse()+next.nodes <= p.limit), nil
}

// readFree reads what an idle landscape has free. enough is whether that worked
// and every declared pool has its count. A landscape without any pool, or a quota
// that no longer caps the project, is an error at once. Any other failed reading
// is an outage, which has its own limit.
func (p *hardwarePool) readFree(ctx context.Context) (c hardwareCapacity, enough bool, err error) {
	if p.fatal != nil {
		return c, false, p.fatal
	}
	began := time.Now()
	c, err = p.runner.capacity(ctx, false)
	short := errors.Is(err, errHardwareCapacityInsufficient)
	switch {
	case ctx.Err() != nil:
		return c, false, ctx.Err()
	case short && len(c.Pools) == 0 || beyondRepair(err):
		return c, false, err
	case err != nil && !short:
		p.unread(&p.dark, began, err)
		return c, false, nil
	}
	p.dark = outage{}
	p.setLimit(c)
	return c, !short, nil
}

// drain waits until nothing is being released any more.
func (p *hardwarePool) drain(ctx context.Context) error {
	for len(p.ledger.pending) > 0 {
		p.readUsage(ctx)
		if len(p.ledger.pending) == 0 {
			break
		}
		if late := p.waitedTooLong(); late != nil {
			return late
		}
		p.reportWait("", 1)
		if err := pause(ctx, capacityRecheck); err != nil {
			return err
		}
	}
	return nil
}

func pause(ctx context.Context, length time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(length):
		return nil
	}
}

// neverFree says who has the servers that a case waited for.
func (p *hardwarePool) neverFree(name string) error {
	who := ""
	if p.ledger.foreign > 0 {
		who = fmt.Sprintf(". Clusters that this run didn't make have %d of the project's nodes", p.ledger.foreign)
	}
	if p.ledger.others > 0 {
		who += fmt.Sprintf(". Other projects have %d nodes on the organization's quota", p.ledger.others)
	}
	return fmt.Errorf("%w: servers still unavailable after %s for %s%s", errHardwareCapacityInsufficient, serverWait, name, who)
}

// reportWait says once why nothing starts.
func (p *hardwarePool) reportWait(name string, attempt int) {
	if attempt == 0 {
		fmt.Fprintf(p.report, "Waiting up to %s for servers before %s.\n", serverWait, name)
	}
	if len(p.ledger.pending) > 0 && p.ledger.pending[0] != p.named {
		p.named = p.ledger.pending[0]
		fmt.Fprintf(p.report, "The project still counts %d nodes of %s.\n", p.named.nodes, p.named.name)
	}
}

// setLimit takes what the run may hold from a complete reading. How much of it
// is free right now doesn't change it.
func (p *hardwarePool) setLimit(c hardwareCapacity) { p.poolCount, p.limit = len(c.Pools), c.limit() }

// before schedules larger cases first and fills unused capacity with smaller
// cases. Cases that require the entire budget run alone and go last so other
// cases can report results sooner.
func (p *hardwarePool) before(a, b pooledCase) int {
	last := func(c pooledCase) int {
		switch {
		case !p.open(c):
			return 2
		case c.most() >= p.limit:
			return 1
		}
		return 0
	}
	return cmp.Or(cmp.Compare(last(a), last(b)), cmp.Compare(b.most(), a.most()), cmp.Compare(a.place, b.place))
}

// observe requires a complete inventory. Running cases can leave fewer servers
// free than requested without making the reading incomplete.
func (p *hardwarePool) observe(ctx context.Context) int64 {
	if !p.readUsage(ctx) {
		return 0
	}
	began := time.Now()
	capacity, err := p.runner.capacity(ctx, true)
	if err != nil && !errors.Is(err, errHardwareCapacityInsufficient) {
		p.unread(&p.dark, began, err)
		return 0
	}
	p.dark = outage{}
	var declared int64
	for _, pool := range capacity.Pools {
		declared += pool.Required
	}
	if len(capacity.Pools) < p.poolCount || declared < p.limit {
		return 0
	}
	free := p.free(capacity)
	for _, c := range p.active {
		// An immediate reread can still show the machines a case just reserved.
		if began.Before(c.started.Add(capacityRecheck)) {
			p.available.reserve(c.machines)
		}
	}
	return free
}

// free records which machines are free on this reading. The quota limits
// the total, while each case also has to fit its own machine types.
func (p *hardwarePool) free(c hardwareCapacity) int64 {
	p.available = machineCounts{}
	var free int64
	for _, pool := range c.Pools {
		p.available[pool.MachineType] += pool.Free
		free += pool.Free
	}
	if c.QuotaHeadroom != nil {
		free = min(free, *c.QuotaHeadroom)
	}
	return min(c.Budget, free)
}

// Cases needing servers keep the timer running even if none fit by count.
func (p *hardwarePool) fitsBeside(free int64, next pooledCase) (fits, short bool) {
	fits = next.nodes <= free && p.available.fits(next.machines) && (next.nodes == 0 || p.inUse()+next.nodes <= p.limit) && p.canFinish(next) && (next.cluster == "" || !p.clusters[next.cluster])
	return fits, !fits && next.nodes > 0
}

func (p *hardwarePool) begin(ctx context.Context, next pooledCase) {
	if d, ok := p.runner.(*hardwareReleaseDriver); ok {
		if err := d.startAttempt(next.step.releaseStep); err != nil {
			p.fail(next.step, err)
			p.settle(next.step)
			return
		}
	}
	p.available.reserve(next.machines)
	p.running++
	p.clusters[next.cluster] = true
	own, cancel := context.WithCancel(ctx)
	p.active = append(p.active, &activeCase{pooledCase: next, holds: next.nodes, started: time.Now(), cancel: cancel})
	next.step.running++
	if next.step.started.IsZero() {
		next.step.started = time.Now()
	}
	fmt.Fprintf(p.report, "Run %s on %s. It needs %d nodes, and %d of %d are now in use.\n",
		next.name, next.step.CLI, next.nodes, p.inUse(), p.limit)
	go func() {
		note, err := next.run(own)
		p.results <- pooledResult{next, note, err}
	}()
}

func (p *hardwarePool) wait(ctx context.Context, short bool) {
	var recheck, desks <-chan time.Time
	if slices.ContainsFunc(p.active, func(c *activeCase) bool { return c.desk != nil }) {
		look := time.NewTimer(deskPoll)
		defer look.Stop()
		desks = look.C
	}
	// A cancelled run reads nothing more. A reading that stays due would keep it
	// spinning while its cases clean up.
	if next := p.nextLook(short); !next.IsZero() && ctx.Err() == nil {
		timer := time.NewTimer(time.Until(next))
		defer timer.Stop()
		recheck = timer.C
	}
	select {
	case result := <-p.results:
		p.finish(ctx, result)
	case <-recheck:
	case <-desks:
		p.readDesks()
	}
}

func (p *hardwarePool) finish(ctx context.Context, result pooledResult) {
	step, err := result.step, result.err
	p.running--
	ended := p.retire(result.pooledCase)
	made, unread := ended.clusters()
	p.ledger.own(ended.maker(), made)
	// A case that never got past the quota has no servers to give back.
	if !errors.Is(err, errQuotaRefused) || unread != nil || len(made) > 0 {
		p.ledger.giveBack(result.name, ended.maker(), ended.holds)
	}
	if unread != nil {
		fmt.Fprintf(p.report, "Can't read which clusters %s made: %v\n", result.name, unread)
	}
	err = errors.Join(ended.broken, err)
	delete(p.clusters, result.cluster)
	step.running--
	if p.crowdedOut(ctx, ended, err) {
		if err = p.waitAgain(result.pooledCase, err); err == nil {
			return
		}
	}
	if err == nil && step.many {
		err = p.runner.passed(step.releaseStep, result.name)
	}
	step.note = result.note
	if err == nil {
		step.left--
	} else {
		if step.many {
			err = fmt.Errorf("%s: %w", result.name, err)
		}
		p.fail(step, err)
	}
	p.settle(step)
}

// fail notes why a case didn't pass. The run only goes on when the case waits
// for hardware, or when the previous release never created its cluster.
func (p *hardwarePool) fail(step *pooledStep, err error) {
	step.err = errors.Join(step.err, err)
	unsafe := errors.Is(err, errHardwareLeftover) || errors.Is(err, errUsageUnknown) || beyondRepair(err)
	if row := failedHardwareRow(step.releaseStep, err); unsafe || !row.WaitingForHardware && row.Status != proofNotProven {
		err = fmt.Errorf("%s: %w", stageName(step.releaseStep), err)
		if p.keepGoing && !unsafe && (len(p.gates) == 0 || step.Step != p.gates[0]) {
			p.failed = errors.Join(p.failed, err)
		} else {
			p.stopped = errors.Join(p.stopped, err)
		}
	}
}

// settle records a step once nothing of it runs and it passed or failed.
func (p *hardwarePool) settle(step *pooledStep) {
	if step.recorded || step.running > 0 || step.err == nil && step.left > 0 {
		return
	}
	row := releaseProofRow{releaseStep: step.releaseStep, Status: proofPassed, Reason: p.passNote}
	if step.err != nil {
		row = failedHardwareRow(step.releaseStep, step.err)
	}
	if step.Step == stepRest {
		growth, comparison, _ := strings.Cut(step.note, " ")
		row.PoolGrowth = growth
		row.FakeDrift, row.restRunID, _ = strings.Cut(comparison, " ")
	} else if step.err == nil && step.note != "" {
		row.Reason = step.note
	}
	if row.Status == proofNotProven {
		p.unproven = append(p.unproven, step.releaseStep)
	}
	p.closeGate(step, row.Status == proofPassed)
	p.record(step, row)
}

func (p *hardwarePool) record(step *pooledStep, row releaseProofRow) {
	step.recorded = true
	row.started = step.started
	cause := step.err
	if cause != nil {
		cause = fmt.Errorf("%s: %w", stageName(step.releaseStep), cause)
	}
	p.stopped = errors.Join(p.stopped, p.journal(row, cause))
}

// failedHardwareRow is the row of a step that stopped with err.
func failedHardwareRow(step releaseStep, err error) releaseProofRow {
	row := releaseProofRow{releaseStep: step, Status: proofFailed}
	if hardwareTier(step) == 3 && (errors.Is(err, errHardwareCapacityInsufficient) || errors.Is(err, errHardwareStorageUnavailable)) {
		row.WaitingForHardware, row.Reason = true, err.Error()
	}
	if errors.Is(err, errHardwareScaleMinimum) {
		row.Reason = err.Error()
	}
	if errors.Is(err, errPreviousReleaseCreate) {
		row.Status, row.Reason = proofNotProven, notProvenReason
	}
	return row
}

// lockedWriter lets cases that run at once share the report.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
