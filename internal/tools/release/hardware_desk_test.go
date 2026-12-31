package main

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// deskLandscape runs one case that asks for a server while its files are gone,
// beside one that has nothing to do with it.
type deskLandscape struct {
	landscape
	dir      string
	spoil    func(dir string) error
	askedAt  time.Time
	stopped  time.Time
	besides  error // of the other case's context at its end
	later    bool  // a third case ran
	cleaned  bool
	exitZero bool
}

func (d *deskLandscape) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	asks := hardwareCase{name: "asks", nodes: 1, peak: 2, cluster: "one"}
	if err := (&hardwareReleaseDriver{directory: d.dir}).openDesk(&asks); err != nil {
		return nil, err
	}
	asks.run = func(ctx context.Context) (string, error) {
		<-time.After(time.Minute)
		d.askedAt = time.Now()
		if err := d.spoil(asks.desk.Dir); err != nil {
			return "", err
		}
		if err := hardwareturn.At(asks.desk.Dir).Grow(ctx); err == nil {
			return "", errors.New("got a server without an answer")
		}
		<-ctx.Done()
		d.stopped = time.Now()
		if d.exitZero {
			return "", nil
		}
		return "", ctx.Err()
	}
	return []hardwareCase{asks,
		{name: "besides", nodes: 1, run: func(ctx context.Context) (string, error) {
			<-time.After(5 * time.Hour)
			d.besides = ctx.Err()
			return "", nil
		}},
		{name: "later", nodes: 1, cluster: "one", run: func(context.Context) (string, error) {
			d.later = true
			return "", nil
		}}}, nil
}

func (d *deskLandscape) sweep(context.Context, releaseStep) error {
	d.cleaned = true
	return nil
}

// TestALostRequestIsAskedAgain checks that a request is resent if it disappears
// before the runner reads it.
func TestALostRequestIsAskedAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		grown := time.Duration(0)
		c := hardwareCase{name: "asks", nodes: 1, peak: 2}
		if err := (&hardwareReleaseDriver{directory: dir}).openDesk(&c); err != nil {
			t.Fatal(err)
		}
		c.run = func(ctx context.Context) (string, error) {
			asked := time.Now()
			time.AfterFunc(time.Millisecond, func() {
				if err := os.Rename(c.desk.Dir+"/request", c.desk.Dir+"/lost"); err != nil {
					t.Error(err)
				}
			})
			err := hardwareturn.At(c.desk.Dir).Grow(ctx)
			grown = time.Since(asked)
			return "", err
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		if _, err := runHardwareStep(ctx, oneCase{landscape: &landscape{budget: 3}, c: c}, coreStep); err != nil || grown > time.Minute {
			t.Errorf("the case grew after %s: %v", grown, err)
		}
	})
}

type oneCase struct {
	*landscape
	c hardwareCase
}

func (o oneCase) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	return []hardwareCase{o.c}, nil
}

// TestARequestThatCannotBeAnsweredStopsItsCase checks that an unreadable
// request or unwritable response stops the case promptly. The cluster still
// exists, so no new case may start.
func TestARequestThatCannotBeAnsweredStopsItsCase(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		spoil    func(string) error
		exitZero bool
	}{
		"the answer can't be written":              {spoil: func(dir string) error { return os.Mkdir(dir+"/granted", 0o700) }},
		"the answer can't be written, child exits": {spoil: func(dir string) error { return os.Mkdir(dir+"/granted", 0o700) }, exitZero: true},
		"the request can't be read":                {spoil: func(dir string) error { return os.Mkdir(dir+"/request", 0o700) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				d := &deskLandscape{landscape: landscape{budget: 3}, dir: dir, spoil: tc.spoil, exitZero: tc.exitZero}
				run := hardwareRun{runner: d, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
				run.perform(t.Context(), []releaseStep{coreStep}, "")
				err := run.sweep(t.Context(), releaseStep{hardwareTerraform, stepSweep})
				if !errors.Is(err, errHardwareLeftover) || !strings.Contains(err.Error(), "asks was stopped") {
					t.Errorf("the run returned %v, want one that names the case", err)
				}
				if waited := d.stopped.Sub(d.askedAt); waited < deskLimit || waited > deskLimit+capacityRecheck+3*deskPoll {
					t.Errorf("the case was stopped after %s, want %s", waited, deskLimit)
				}
				if d.besides != nil || d.later || !d.cleaned {
					t.Errorf("the other case ended with %v, a later one ran = %t, swept = %t", d.besides, d.later, d.cleaned)
				}
			})
		})
	}
}

// TestAnUnreadableGateStopsNoCase checks that an unreadable gate delays other
// cases until the step finishes but lets the reporting case continue.
func TestAnUnreadableGateStopsNoCase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		phases := requiredPhases(false)
		// With more servers than any case needs, the smaller ones start at the gate.
		l := &phasedLandscape{landscape: landscape{budget: 12}, phases: phases, dir: dir}
		if err := l.schedule(t, ""); err != nil {
			t.Fatal(err)
		}
		opened := l.firstHeld(testmatrix.PipelineNewClusterTest)
		if opened.start.After(l.phaseEnd(stepUpgrade, 1)) {
			t.Fatal("nothing starts at the gate, so this shows nothing")
		}
		l = &phasedLandscape{landscape: landscape{budget: 12}, phases: phases, dir: dir, spoilGates: true}
		if err := l.schedule(t, ""); err != nil {
			t.Fatalf("a gate that can't be read stopped the run: %v", err)
		}
		end := l.phaseEnd(stepUpgrade, len(phases[stepUpgrade])-1)
		if first := l.firstHeld(testmatrix.PipelineNewClusterTest); first.start.Before(end) {
			t.Errorf("a case started %s before the upgrade ended, without a gate", end.Sub(first.start))
		}
	})
}

// firstHeld is the first stretch of a case's cluster.
func (l *phasedLandscape) firstHeld(name string) landscapeRun {
	i := slices.IndexFunc(l.held, func(run landscapeRun) bool { return run.name == name })
	if i < 0 {
		return landscapeRun{}
	}
	return l.held[i]
}

// TestAnAnswersClockRunsOnlyWhileOneIsDue checks that failed writes hours apart
// don't count as a continuous failure if no response was due in between.
func TestAnAnswersClockRunsOnlyWhileOneIsDue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		desk := &hardwareturn.Desk{Dir: dir}
		begin, room := time.Now(), int64(3)
		l := &countedLandscape{landscape: landscape{budget: 3, free: func() int64 { return room }}}
		stopped := false
		c := &activeCase{pooledCase: pooledCase{hardwareCase: hardwareCase{name: "asks", nodes: 1, peak: 2, desk: desk}}, holds: 1, started: begin,
			request: &hardwareturn.Request{Peak: true}, cancel: func() { stopped = true }}
		p := hardwarePool{runner: l, report: io.Discard, ledger: &usageLedger{}, limit: 3, poolCount: 1, running: 1, active: []*activeCase{c}}
		if err := os.Mkdir(dir+"/granted", 0o700); err != nil {
			t.Fatal(err)
		}
		look := func(free int64, wait time.Duration) {
			<-time.After(wait)
			room = free
			p.growWaiting(t.Context())
		}
		look(3, 0)               // can't be written
		look(0, capacityRecheck) // no server, so nothing is due
		look(3, time.Hour)       // can't be written
		if stopped {
			t.Fatal("two failed answers an hour apart stopped the case")
		}
		look(3, deskLimit)
		if !stopped || c.broken == nil {
			t.Error("an answer that couldn't be written for five minutes didn't stop the case")
		}
	})
}
