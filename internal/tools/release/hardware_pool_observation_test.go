package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Times are in virtual seconds. A case reserves its peak at admission, but
// the landscape sees it only from acquisition through release.
type serverUse struct {
	nodes               int64
	delay, run, release int
}

type serverSchedule struct {
	landscape
	t     *testing.T
	uses  []serverUse
	epoch time.Time

	mu                 sync.Mutex
	reserved, occupied int64
	clusters           map[int]int64
	starts, idle       []time.Time
	reads              []time.Duration
}

func (s *serverSchedule) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	var cases []hardwareCase
	for i, use := range s.uses {
		own := func() ([]string, error) { return []string{fmt.Sprint(i)}, nil }
		cases = append(cases, hardwareCase{name: fmt.Sprint(i), nodes: use.nodes, made: own, run: func(context.Context) (string, error) {
			s.event(i, use.nodes, 0)
			<-time.After(time.Duration(use.delay) * time.Second)
			s.event(i, 0, use.nodes)
			s.list(i, use.nodes)
			<-time.After(time.Duration(use.run) * time.Second)
			s.event(i, 0, 0)
			s.list(i, 0)
			release := func() { s.event(i, -use.nodes, -use.nodes) }
			if use.release == 0 {
				release()
			} else {
				time.AfterFunc(time.Duration(use.release)*time.Second, release)
			}
			return "", nil
		}})
	}
	return cases, nil
}

func (s *serverSchedule) event(i int, reserved, occupied int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.check()
	if reserved > 0 {
		s.starts[i] = time.Now()
	}
	s.reserved += reserved
	s.occupied += occupied
	s.check()
}

// list puts a case's cluster on the platform's list, or takes it off.
func (s *serverSchedule) list(i int, nodes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clusters[i] = nodes; nodes == 0 {
		delete(s.clusters, i)
	}
}

func (s *serverSchedule) usage(context.Context) (projectUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := projectUsage{at: time.Now(), used: new(s.occupied)}
	for i, nodes := range s.clusters {
		u.clusters = append(u.clusters, projectCluster{uid: fmt.Sprint(i), nodes: nodes})
	}
	return u, nil
}

// Check both ends of each interval so a late start can't hide an idle server.
func (s *serverSchedule) check() {
	if s.reserved > s.budget || s.occupied > s.reserved {
		s.t.Errorf("at %s, %d reserved and %d occupied, limit %d", time.Since(s.epoch), s.reserved, s.occupied, s.budget)
	}
	for i, use := range s.uses {
		switch {
		case !s.starts[i].IsZero() || s.reserved+use.nodes > s.budget:
			s.idle[i] = time.Time{}
		case s.idle[i].IsZero():
			s.idle[i] = time.Now()
		case time.Since(s.idle[i]) > 2*capacityRecheck:
			s.t.Errorf("case %d fits but waited %s at %s", i, time.Since(s.idle[i]), time.Since(s.epoch))
			s.idle[i] = time.Now()
		}
	}
}

func (s *serverSchedule) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.check()
	if busy {
		s.reads = append(s.reads, time.Since(s.epoch))
	}
	c, err := s.landscape.capacity(ctx, busy)
	c.Pools[0].Free -= s.occupied
	if busy && s.occupied > 0 {
		// A complete reading below the declared pool size reports a shortage.
		err = errHardwareCapacityInsufficient
	}
	return c, err
}

func runServerSchedule(t *testing.T, uses ...serverUse) *serverSchedule {
	t.Helper()
	s := &serverSchedule{landscape: landscape{budget: 3}, t: t, uses: uses, epoch: time.Now(), clusters: map[int]int64{},
		starts: make([]time.Time, len(uses)), idle: make([]time.Time, len(uses))}
	if _, err := runHardwareStep(t.Context(), s, coreStep); err != nil {
		t.Fatal(err)
	}
	for i, start := range s.starts {
		if start.IsZero() {
			t.Errorf("case %d never ran", i)
		}
	}
	return s
}

func TestPoolObservesFullBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := runServerSchedule(t, serverUse{1, 1, 10800, 0}, serverUse{1, 2, 7200, 0},
			serverUse{1, 3, 3600, 0}, serverUse{1, 5, 300, 0}, serverUse{1, 6, 350, 0})
		if got := s.starts[3].Sub(s.epoch); got != 61*capacityRecheck {
			t.Errorf("first replacement at %s, want the first reading after release", got)
		}
		for i, at := range s.readingsBefore(time.Hour) {
			if at != time.Duration(i)*capacityRecheck {
				t.Fatalf("busy read %d at %s, want one each interval", i, at)
			}
		}
		if got := len(s.readingsBefore(time.Hour)); got != 60 {
			t.Errorf("%d busy reads in the first hour, want 60", got)
		}
	})
}

func (s *serverSchedule) readingsBefore(end time.Duration) []time.Duration {
	for i, at := range s.reads {
		if at >= end {
			return s.reads[:i]
		}
	}
	return s.reads
}

func TestPoolFinishBeforeObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := runServerSchedule(t, serverUse{1, 1, 900, 0}, serverUse{1, 2, 750, 0},
			serverUse{1, 3, 150, 0}, serverUse{1, 2, 10, 5}, serverUse{1, 1, 180, 0})
		if got := s.starts[4].Sub(s.starts[3]); got != capacityRecheck {
			t.Errorf("after a case between readings, started the next %s later", got)
		}
	})
}

func TestPoolTwoFinishesBetweenReadings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := runServerSchedule(t, serverUse{1, 5, 900, 0}, serverUse{1, 1, 130, 8},
			serverUse{1, 2, 150, 10}, serverUse{1, 4, 300, 0}, serverUse{1, 3, 200, 0})
		for _, start := range s.starts[3:] {
			if start.Sub(s.epoch) != 3*capacityRecheck {
				t.Errorf("replacement at %s, want both at the next reading", start.Sub(s.epoch))
			}
		}
	})
}

func TestPoolServerSimulation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runServerSchedule(t,
			serverUse{2, 25, 430, 85}, serverUse{1, 70, 171, 0},
			serverUse{1, 5, 640, 0}, serverUse{2, 43, 242, 95},
			serverUse{1, 32, 155, 46}, serverUse{1, 2, 320, 18},
			serverUse{2, 12, 550, 21}, serverUse{1, 84, 210, 90},
			serverUse{2, 75, 365, 17}, serverUse{1, 11, 345, 67},
			serverUse{1, 18, 200, 35}, serverUse{1, 27, 440, 75})
	})
}

type interruptedReading struct {
	landscape
	err      error
	required int64
	missing  bool
	used     int64
	clusters []projectCluster
	unread   error
}

func (r *interruptedReading) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	c, err := r.landscape.capacity(ctx, busy)
	c.Pools[0].Required = r.required
	if !r.missing {
		c.Pools = append(c.Pools, hardwarePoolCapacity{Required: 1})
	}
	return c, errors.Join(err, r.err)
}

func (r *interruptedReading) usage(context.Context) (projectUsage, error) {
	return projectUsage{at: time.Now(), used: &r.used, clusters: r.clusters}, r.unread
}

func TestPoolIncompleteReading(t *testing.T) {
	t.Parallel()
	free := int64(3)
	r := &interruptedReading{landscape: landscape{budget: 3, free: func() int64 { return free }}, required: 3}
	own := func() ([]string, error) { return []string{"running"}, nil }
	p := hardwarePool{runner: r, report: io.Discard, ledger: &usageLedger{}, running: 1,
		active: []*activeCase{{pooledCase: pooledCase{hardwareCase: hardwareCase{made: own}}, holds: 1, started: time.Now()}}}
	p.setLimit(hardwareCapacity{Budget: 3, Pools: []hardwarePoolCapacity{{Required: 3, Free: 3}, {Required: 1, Free: 1}}})
	p.readUsage(t.Context())
	p.ledger.giveBack("finished", "finished", 1)
	next := pooledCase{hardwareCase: hardwareCase{nodes: 2}}
	check := func(want bool) {
		t.Helper()
		fits, short := p.fitsBeside(p.observe(t.Context()), next)
		if fits != want || short == want {
			t.Errorf("free %d, required %d, used %d, errors %v and %v: fits %t, short %t, %d in use", free, r.required, r.used, r.err, r.unread, fits, short, p.inUse())
		}
	}
	r.used, r.clusters = 2, []projectCluster{{uid: "running", nodes: 1}}
	check(false) // The finished case's server still counts.
	r.used, r.unread = 1, errors.New("lost reading")
	check(false)
	r.unread, r.err = nil, errors.New("lost reading")
	check(false)
	r.err, r.required, r.missing = errHardwareCapacityInsufficient, 1, true
	check(false) // The missing pool may be the one without a free server.
	r.required = 3
	check(false) // A single pool may cover the budget but still give a partial count.
	r.err, r.missing, free = nil, false, 1
	check(false) // The quota has room, and the pool doesn't.
	free = 3
	check(true)
}

type slowObservation struct {
	landscape
	epoch   time.Time
	blocked bool
	started atomic.Bool
}

func (s *slowObservation) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	return []hardwareCase{
		{name: "large", nodes: 2, run: func(context.Context) (string, error) {
			<-time.After(capacityRecheck + 5*time.Second)
			return "", nil
		}},
		{name: "fails", nodes: 1, run: func(context.Context) (string, error) {
			<-time.After(capacityRecheck + 10*time.Second)
			return "", errNewBuild
		}},
		{name: "waiting", nodes: 1, run: func(context.Context) (string, error) {
			s.started.Store(true)
			return "", nil
		}},
	}, nil
}

func (s *slowObservation) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	if busy && time.Since(s.epoch) == capacityRecheck {
		s.blocked = true
		// Both a pass and a failure arrive during this full-budget read.
		<-time.After(15 * time.Second)
	}
	return s.landscape.capacity(ctx, busy)
}

func TestPoolFailureDuringObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &slowObservation{landscape: landscape{budget: 3}, epoch: time.Now()}
		_, err := runHardwareStep(t.Context(), s, coreStep)
		if !s.blocked || !errors.Is(err, errNewBuild) || s.started.Load() {
			t.Errorf("blocked %t, failure %v, waiting case started %t", s.blocked, err, s.started.Load())
		}
	})
}
