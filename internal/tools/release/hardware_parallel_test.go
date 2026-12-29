package main

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// freeAt is how many of the three servers the quota had left at a time, in a run
// that is over.
func (l *phasedLandscape) freeAt(at time.Time) int64 {
	free := l.budget
	for _, run := range l.held {
		if !at.Before(run.start) && at.Before(run.end) {
			free -= run.nodes
		}
	}
	for _, back := range l.late {
		if from := back.end.Add(-l.freed); !at.Before(from) && at.Before(back.end) {
			free -= back.nodes
		}
	}
	return free
}

// oneServerCasesAt counts the cases that never need more than one server and run
// or still wait at a time. The early deletes wait on purpose until nothing else is
// left, so they don't count.
func (l *phasedLandscape) oneServerCasesAt(at time.Time) (running, waiting int) {
	for name, phases := range l.phases {
		peak := int64(0)
		for _, phase := range phases {
			peak = max(peak, phase.nodes)
		}
		if peak != 1 || name == testmatrix.PipelineEarlyDeleteTest {
			continue
		}
		start, end := l.phaseEnd(name, 0).Add(-hours(phases[0].hours)), l.phaseEnd(name, len(phases)-1)
		switch {
		case at.Before(start):
			waiting++
		case at.Before(end):
			running++
		}
	}
	return running, waiting
}

func hours(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

// growingAt reports whether a case is waiting to add a server at this time.
// Starting more cases could prevent it from acquiring that server.
func (l *phasedLandscape) growingAt(at time.Time) bool {
	for i, run := range l.held {
		for _, next := range l.held[i+1:] {
			if next.name == run.name {
				if at.After(run.end) && at.Before(next.start) {
					return true
				}
				break
			}
		}
	}
	return false
}

// TestOneServerCasesFillTheRunsServers checks that waiting cases start as soon
// as they fit on the available servers.
func TestOneServerCasesFillTheRunsServers(t *testing.T) {
	sizes := productionSizes(t)
	for _, tc := range []struct {
		name  string
		slow  bool
		freed time.Duration
	}{
		{"typical times, the quota lets go after 30 s", false, 30 * time.Second},
		{"typical times, the quota lets go after 20 min", false, 20 * time.Minute},
		{"slow times, the quota lets go after 30 s", true, 30 * time.Second},
		{"slow times, the quota lets go after 20 min", true, 20 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				l := &phasedLandscape{landscape: landscape{budget: 3}, phases: resize(t, requiredPhases(tc.slow), sizes), dir: dir, freed: tc.freed}
				if err := l.schedule(t, ""); err != nil {
					t.Fatal(err)
				}
				t.Logf("%s: %.1f hours", tc.name, l.held[len(l.held)-1].end.Sub(begin).Hours())
				l.requireNoIdleServer(t, begin)
				if peak := l.mostHeld(); peak != 3 {
					t.Errorf("held up to %d servers, want all 3 and no more", peak)
				}
			})
		})
	}
}

func (l *phasedLandscape) requireNoIdleServer(t *testing.T, begin time.Time) {
	t.Helper()
	most, idle := 0, 0
	for at := l.phaseEnd(stepUpgrade, 0).Add(time.Second); at.Before(time.Now()); at = at.Add(capacityRecheck) {
		running, waiting := l.oneServerCasesAt(at)
		most = max(most, running)
		if waiting == 0 || l.freeAt(at) == 0 || l.growingAt(at) {
			idle = 0
			continue
		}
		if idle++; idle == 3 {
			t.Errorf("%.2f hours in, %d servers are free and %d one-server cases wait", at.Sub(begin).Hours(), l.freeAt(at), waiting)
		}
	}
	if most != 3 {
		t.Errorf("at most %d one-server cases ran side by side, want 3", most)
	}
}

// productionSizes are the required set's cases as the release run plans them.
func productionSizes(t *testing.T) map[string]hardwareCase {
	t.Helper()
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.2")
	d := hardwarePlatformDriver(t, 3, 0)
	d.do["LIVE_WORKERS"] = "1"
	sizes := map[string]hardwareCase{}
	for _, step := range fixtureHardwareSteps() {
		if step.Step == stepPreflight || step.Step == stepSweep {
			continue
		}
		cases, err := d.cases(t.Context(), step)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			if c.most() > 0 && c.made == nil {
				t.Errorf("nobody knows which clusters %s makes", c.name)
			}
			if c.most() > 0 {
				sizes[c.name] = c
			}
		}
	}
	return sizes
}

// resize gives the hours of each case the servers it has in production. A case
// that has other phases there than here fails the test.
func resize(t *testing.T, phases map[string][]clusterPhase, sizes map[string]hardwareCase) map[string][]clusterPhase {
	t.Helper()
	for name, c := range sizes {
		own, ok := phases[name]
		if !ok {
			t.Fatalf("%s runs in production and not here", name)
		}
		first := own[0].nodes
		if grows := slices.ContainsFunc(own, func(p clusterPhase) bool { return p.nodes > first }); grows != (c.most() > c.nodes) {
			t.Fatalf("%s grows here = %t, and holds %d to %d servers in production", name, grows, c.nodes, c.most())
		}
		own = slices.Clone(own)
		for i := range own {
			if own[i].nodes > first {
				own[i].nodes = c.most()
			} else {
				own[i].nodes = c.nodes
			}
		}
		phases[name] = own
	}
	return phases
}
