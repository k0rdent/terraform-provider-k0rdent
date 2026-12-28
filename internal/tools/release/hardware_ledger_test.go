package main

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

func TestLedger(t *testing.T) {
	t.Parallel()
	start := time.Now()
	at := func(minute int) time.Time { return start.Add(time.Duration(minute) * time.Minute) }
	count := func(nodes int64) *int64 { return &nodes }
	const none = -1
	type step struct {
		minute  int
		used    *int64
		listed  []projectCluster
		running []claimant
		back    int64 // nodes a case gives back after the reading
		held    int64
		left    int // releases, if the step says so, or none
	}
	a, b := projectCluster{uid: "a", nodes: 1}, projectCluster{uid: "b", nodes: 1}
	theirs := projectCluster{uid: "theirs", nodes: 1, foreign: true}
	runs := func(name string, nodes int64, made ...string) claimant { return claimant{name, name, nodes, made} }
	for name, steps := range map[string][]step{
		"somebody else's servers count too": {
			{minute: 0, used: count(1), listed: []projectCluster{theirs}, held: 1},
			{minute: 1, used: count(2), listed: []projectCluster{theirs, b}, running: []claimant{runs("it", 1, "b")}, held: 1},
			{minute: 2, used: count(1), listed: []projectCluster{b}, running: []claimant{runs("it", 1, "b")}, held: 0},
		},
		"somebody else's server isn't a late release": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("ended", 1, "a")}, back: 1, held: 1, left: 1},
			{minute: 2, used: count(2), listed: []projectCluster{theirs}, held: 2, left: 1},
			{minute: 3, used: count(1), listed: []projectCluster{theirs}, held: 1, left: none},
		},
		"somebody else's cluster stays unclaimed by a case without one": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(1), listed: []projectCluster{theirs}, running: []claimant{runs("it", 1)}, held: 1},
		},
		"a reading from before the end confirms nothing": {
			{minute: 4, used: count(0)},
			{minute: 5, used: count(0), back: 2, held: 2, left: 1},
			{minute: 5, used: count(2), held: 2, left: 1},
			{minute: 6, used: count(0), left: none},
		},
		"the quota still counts it": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("ended", 1, "a")}, back: 1, held: 1},
			{minute: 2, used: count(1), held: 1},
			{minute: 3, used: count(0), held: 0},
		},
		"a case that runs doesn't hide the server of one that ended": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("ended", 1, "a")}, back: 1, held: 1},
			{minute: 3, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("it", 1)}, held: 1},
			{minute: 4, used: count(2), listed: []projectCluster{b}, running: []claimant{runs("it", 1, "b")}, held: 1},
			{minute: 5, used: count(1), listed: []projectCluster{b}, running: []claimant{runs("it", 1, "b")}, held: 0},
		},
		"one of two is off": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(2), listed: []projectCluster{a, b}, running: []claimant{runs("ended", 1, "a"), runs("other", 1, "b")}, back: 1, held: 1},
			{minute: 2, used: count(2), listed: []projectCluster{b}, running: []claimant{runs("other", 1, "b")}, back: 1, held: 2},
			{minute: 3, used: count(1), held: 1},
			{minute: 4, used: count(0), held: 0},
		},
		"one is still being deleted and the other is off": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(3), listed: []projectCluster{{uid: "a", nodes: 2}, b}, running: []claimant{runs("ended", 2, "a"), runs("other", 1, "b")}, back: 2, held: 2},
			{minute: 2, used: count(3), listed: []projectCluster{b}, running: []claimant{runs("other", 1, "b")}, back: 1, held: 3},
			{minute: 3, used: count(1), listed: []projectCluster{b}, held: 1, left: 1},
			{minute: 4, used: count(0), held: 0},
		},
		"a cluster that shrank": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(2), listed: []projectCluster{{uid: "a", nodes: 2}}, running: []claimant{runs("ended", 2, "a")}, back: 1, held: 1},
			{minute: 3, used: count(2), listed: []projectCluster{a}, running: []claimant{runs("ended", 1, "a")}, held: 1},
			{minute: 4, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("ended", 1, "a")}, held: 0},
		},
		"a failed create keeps its object and no server": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(0), listed: []projectCluster{{uid: "a"}}, back: 1, held: 1},
			{minute: 2, used: count(0), listed: []projectCluster{{uid: "a"}}, held: 0},
		},
		"between two clusters of one case": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(1), running: []claimant{runs("it", 1)}, held: 1},
		},
		"a case between two clusters doesn't claim what another left": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("it", 1, "a")}},
			{minute: 3, used: count(2), listed: []projectCluster{a, b}, running: []claimant{runs("it", 1, "a"), runs("ended", 1, "b")}, back: 1, held: 1},
			{minute: 5, used: count(1), listed: []projectCluster{b}, running: []claimant{runs("it", 1, "a")}, held: 1},
			{minute: 6, used: count(0), running: []claimant{runs("it", 1, "a")}, held: 0},
		},
		"a cluster that only its last case knew": {
			{minute: 0, used: count(1), listed: []projectCluster{a}, held: 1},
		},
		"two cases of one size made theirs in the same minute, and one ends": {
			{minute: 0, used: count(0)},
			{minute: 1, used: count(2), listed: []projectCluster{a, b}, running: []claimant{runs("other", 1, "a"), runs("ended", 1, "b")}, back: 1, held: 1},
			{minute: 3, used: count(1), listed: []projectCluster{a}, running: []claimant{runs("other", 1, "a")}, held: 0},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := &usageLedger{}
			for i, s := range steps {
				l.update(projectUsage{at: at(s.minute), used: s.used, clusters: s.listed}, s.running)
				if s.back > 0 {
					l.giveBack("ended", "ended", s.back)
				}
				if got := l.held(); got != s.held {
					t.Fatalf("reading %d holds %d beyond the running cases, want %d", i, got, s.held)
				}
				if s.left != 0 && len(l.pending) != max(0, s.left) {
					t.Fatalf("after reading %d, %d releases are pending, want %d", i, len(l.pending), s.left)
				}
			}
		})
	}
}

func TestReadingTakenAfterReleaseAtTheSameTimeCanConfirmIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &usageLedger{}
		l.giveBack("the earlier attempt", "", 1)
		if got := l.held(); got != 1 {
			t.Fatalf("before the first reading, held %d, want one", got)
		}
		if names := l.update(nothingUsed(), nil); !slices.Equal(names, []string{"the earlier attempt"}) || l.held() != 0 {
			t.Errorf("the first reading confirmed %v and held %d, want the release confirmed and none held", names, l.held())
		}
	})
}

// TestAReleaseIsTimedFromItsClustersAbsence allows up to six hours for
// deletion. The two hours for quota release start after two consecutive
// readings omit the cluster.
func TestAReleaseIsTimedFromItsClustersAbsence(t *testing.T) {
	t.Parallel()
	const there, not = true, false
	own, others := projectCluster{uid: "own", nodes: 1}, projectCluster{uid: "theirs", nodes: 1, foreign: true}
	for name, tc := range map[string]struct {
		lists []bool // whether each reading after the case has its cluster
		gone  int    // the reading that starts the clock, or -1
	}{
		"one reading isn't enough":      {[]bool{there, not}, -1},
		"two are":                       {[]bool{there, not, not, not}, 2},
		"a gap in the list":             {[]bool{there, not, there, not}, -1},
		"it shows up again":             {[]bool{not, not, not, there, there}, -1},
		"it shows up again, and leaves": {[]bool{not, not, not, there, not, not, not}, 5},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now().Add(-time.Hour)
			at := func(minute int) time.Time { return start.Add(time.Duration(minute) * time.Minute) }
			l := &usageLedger{}
			run := []claimant{{"case", "case", 1, []string{"own"}}}
			l.update(projectUsage{at: at(0), used: new(int64)}, run)
			l.update(projectUsage{at: at(1), used: new(int64(1)), clusters: []projectCluster{own}}, run)
			l.pending = []*pendingRelease{{name: "case", maker: "case", nodes: 1, since: at(1).Add(time.Second)}}
			for i, listed := range tc.lists {
				u := projectUsage{at: at(i + 2), used: new(int64(2)), clusters: []projectCluster{others}}
				if listed {
					u.clusters = append(u.clusters, own)
				}
				l.update(u, nil)
			}
			want := time.Time{}
			if tc.gone >= 0 {
				want = at(tc.gone + 2)
			}
			if got := l.pending[0].gone; !got.Equal(want) {
				t.Errorf("the clock started at %v, want %v", got.Sub(start), want.Sub(start))
			}
		})
	}
}

// A running case deletes one cluster and makes the next at once, while the quota
// still counts the first. That isn't a late release of the case that ended.
func TestARunningCasesDeletedClusterIsNoLateRelease(t *testing.T) {
	t.Parallel()
	start := time.Now()
	l := &usageLedger{}
	run := []claimant{{"1 runs", "runs", 1, []string{"first", "second"}}}
	read := func(minute int, used int64, uids ...string) {
		u := projectUsage{at: start.Add(time.Duration(minute) * time.Minute), used: &used}
		for _, uid := range uids {
			u.clusters = append(u.clusters, projectCluster{uid: uid, nodes: 1})
		}
		l.update(u, run)
	}
	names := func() (names []string) {
		for _, p := range l.pending {
			names = append(names, p.name)
		}
		return names
	}
	read(1, 1, "first")
	l.pending = []*pendingRelease{{name: "ended", maker: "0 ended", nodes: 1, since: start.Add(90 * time.Second)}}
	read(2, 2, "first") // the ended case's server counts
	if got := names(); !slices.Equal(got, []string{"ended"}) {
		t.Fatalf("waiting for %v", got)
	}
	read(3, 2, "second") // the first cluster's server now accounts for that usage
	if got := names(); len(got) != 0 {
		t.Errorf("still waiting for %v", got)
	}
	read(4, 2, "second")
	if got := names(); !slices.Equal(got, []string{"runs"}) || l.held() != 1 {
		t.Errorf("waiting for %v with %d held, want the running case's first cluster", got, l.held())
	}
	read(5, 2, "first", "second")
	if got := names(); len(got) != 0 {
		t.Errorf("waiting for %v, although the first cluster is listed again", got)
	}
	read(6, 1, "second")
	read(7, 1, "second")
	if got := names(); len(got) != 0 || l.held() != 0 {
		t.Errorf("waiting for %v with %d held, and nothing is left", got, l.held())
	}
}

// TestAListedClusterKeepsItsRelease checks that a single released server is
// attributed to the case whose cluster disappeared, even if the case with the
// listed cluster ended first.
func TestAListedClusterKeepsItsRelease(t *testing.T) {
	t.Parallel()
	start := time.Now()
	l := &usageLedger{}
	read := func(minute int, used int64, listed ...projectCluster) {
		l.update(projectUsage{at: start.Add(time.Duration(minute) * time.Minute), used: &used, clusters: listed}, nil)
	}
	slow, gone := projectCluster{uid: "slow", nodes: 2}, projectCluster{uid: "gone", nodes: 1}
	l.own("slow", []string{"slow"})
	l.own("gone", []string{"gone"})
	l.pending = []*pendingRelease{{name: "slow", maker: "slow", nodes: 2, since: start}, {name: "gone", maker: "gone", nodes: 1, since: start}}
	read(1, 3, slow, gone)
	read(2, 3, slow)
	read(3, 2, slow)
	if len(l.pending) != 1 || l.pending[0].name != "slow" || l.pending[0].nodes != 2 {
		t.Errorf("%d releases are pending, the first is %+v, want the listed cluster's two nodes", len(l.pending), l.pending[0])
	}
}

// TestAReleaseIsLateOnlyByAReading checks that a gap in quota readings alone
// doesn't establish that a release is late.
func TestAReleaseIsLateOnlyByAReading(t *testing.T) {
	t.Parallel()
	last := time.Now().Add(-time.Hour)
	for held, want := range map[time.Duration]bool{hardwareturn.ReleaseLimit - 10*time.Minute: false, hardwareturn.ReleaseLimit: true} {
		l := &usageLedger{last: &projectUsage{at: last}, pending: []*pendingRelease{{name: "case", nodes: 1, gone: last.Add(-held)}}}
		if late, _ := l.overdue(); (late != nil) != want {
			t.Errorf("a server that the last reading counted after %s is late = %t, want %t", held, late != nil, want)
		}
	}
}

// TestTheLongestGoneReleaseIsConfirmedFirst checks which release remains
// pending when both clusters are gone but usage drops by just one server.
// Either cluster could account for the remaining usage, so the ledger keeps the
// later release time.
func TestTheLongestGoneReleaseIsConfirmedFirst(t *testing.T) {
	t.Parallel()
	now := time.Now()
	l := &usageLedger{last: &projectUsage{at: now}, unclaimed: 1, pending: []*pendingRelease{
		{name: "slow delete", nodes: 1, absent: true, gone: now.Add(-time.Hour)},
		{name: "quick delete", nodes: 1, absent: true, gone: now.Add(-2 * time.Hour)},
	}}
	if names := l.confirm(); !slices.Equal(names, []string{"quick delete"}) || !l.pending[0].gone.Equal(now.Add(-time.Hour)) {
		t.Errorf("confirmed %v, and the clock of what's left started %s ago", names, now.Sub(l.pending[0].gone))
	}
}

// The reading falls between the end of a case's cluster and the end of the case.
// The other project's server is still there, so it can't pass for the release.
func TestAnotherProjectsServerOutlastsACasesEnd(t *testing.T) {
	t.Parallel()
	start := time.Now()
	l := &usageLedger{}
	run := []claimant{{"0 case", "case", 2, []string{"own"}}}
	own := projectCluster{uid: "own", nodes: 2}
	read := func(minute int, used, others int64, running []claimant, listed ...projectCluster) {
		t.Helper()
		l.update(projectUsage{at: start.Add(time.Duration(minute) * time.Minute), used: &used, shared: true, clusters: listed}, running)
		if l.others != others {
			t.Errorf("in minute %d %d nodes are another project's, want %d", minute, l.others, others)
		}
	}
	read(1, 3, 1, run, own)
	read(2, 3, 1, run) // the cluster is gone, and its case still runs
	l.pending = append(l.pending, &pendingRelease{name: "case", maker: "0 case", nodes: 2, since: start.Add(2*time.Minute + time.Second)})
	read(3, 3, 1, nil)
	if len(l.pending) != 1 || l.pending[0].nodes != 2 {
		t.Errorf("%d releases are pending, want the case's two nodes", len(l.pending))
	}
	read(4, 1, 1, nil)
	if len(l.pending) != 0 {
		t.Errorf("still waiting for %+v, and only the other project's server counts", l.pending[0])
	}
	read(5, 0, 0, nil)
}
