package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

// The cap is a setting of the run. A quota that has room for three today says
// nothing about the rest of the run.
func TestAReleaseRunNeedsItsServerCap(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	for raw, refused := range map[string]bool{"": true, "0": true, "1": true, "2": false, "3": false, "4": true, "-1": true, "three": true} {
		d := hardwarePlatformDriver(t, 2, 0)
		d.do[hardwareNodeBudget], d.do[pipelineScopeProject] = raw, "other"
		err := d.prepare(t.Context(), nil)
		if got := err != nil && strings.Contains(err.Error(), hardwareNodeBudget); got != refused {
			t.Errorf("a cap of %q returned %v, want a refusal that names the setting = %t", raw, err, refused)
		}
	}
}

// bookedCase is a case on the simulated platform. It makes each of its clusters
// in turn, and grows the last one to peak if that's more.
type bookedCase struct {
	nodes, peak int64
	clusters    int
	run, delete time.Duration
	leaves      bool // it ends while its last delete still runs
	fails       bool // with errBooked, once its clusters are gone
}

var errBooked = errors.New("the plan isn't empty")

// bookedPlatform simulates the project quota, the cluster list, and a shared
// server pool. It rejects creates and growth above quota. If no other tenant
// holds servers, a quota refusal indicates a scheduling error and fails the
// test.
type bookedPlatform struct {
	t        *testing.T
	seed     uint64
	dir      string
	uses     []bookedCase
	foreign  int64            // what somebody else's clusters have on the quota
	unlisted bool             // they're deleted and still count
	shared   bool             // the quota is the organization's, and foreign is another project's
	crowds   func(i int) bool // a competing reservation before the first create
	silent   func() bool      // a reading doesn't say what the quota counts
	settles  func() time.Duration
	wipes    func() time.Duration
	failures func() error // of a usage reading, if any
	unread   func() error // of a reading of the free servers, if any

	mu      sync.Mutex
	random  *rand.Rand
	booked  map[string]int64 // on the quota
	listed  map[string]int64
	taken   int64 // of the pool, by this run and by wiped servers
	others  int64
	peak    int64
	grown   int
	refused int
	made    map[int]int // clusters of each case
	running map[int]int64
	started map[int]time.Time
	fits    map[int]time.Time
}

const poolServers = 10

func (b *bookedPlatform) onQuota() (ours int64) {
	for _, nodes := range b.booked {
		ours += nodes
	}
	return ours
}

// book updates the cluster's quota usage. Released servers return to the pool
// only after wiping.
func (b *bookedPlatform) book(uid string, nodes int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	change := nodes - b.booked[uid]
	if used := b.onQuota() + b.foreign; change > 0 && used+change > mostServers {
		if b.refused++; b.foreign == 0 {
			b.t.Errorf("seed %d: the run asks for %d servers with %v on the quota", b.seed, change, b.booked)
		}
		return fmt.Errorf("%w: HTTP 409 QUOTA_EXCEEDED: requested %d, %d admissible", errQuotaRefused, change, mostServers-used)
	}
	b.booked[uid] = nodes
	if change > 0 {
		b.taken += change
	} else if change < 0 {
		time.AfterFunc(b.wipes(), func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.taken += change
		})
	}
	b.peak = max(b.peak, b.onQuota())
	return nil
}

// release gives servers back, which the quota never refuses.
func (b *bookedPlatform) release(uid string, nodes int64) {
	if err := b.book(uid, nodes); err != nil {
		b.t.Error(err)
	}
}

// bookOnceThereIsRoom is a fixture's create after its test deleted a cluster. It
// only knows that the name is free, and tries until the quota has room.
func (b *bookedPlatform) bookOnceThereIsRoom(uid string, nodes int64) error {
	for began := time.Now(); ; {
		b.mu.Lock()
		room := b.onQuota()+b.foreign+nodes-b.booked[uid] <= mostServers
		b.mu.Unlock()
		if room {
			return b.book(uid, nodes)
		}
		if time.Since(began) >= hardwareturn.ServerWait {
			return errors.New("the fixture's quota never had room")
		}
		<-time.After(5 * time.Second)
	}
}

func (b *bookedPlatform) list(uid string, nodes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listed[uid] = nodes; nodes == 0 {
		delete(b.listed, uid)
	}
}

// remove deletes a cluster. It returns once its name answers 404, and closes off
// when the quota has let go of it.
func (b *bookedPlatform) remove(uid string, takes time.Duration) (off chan struct{}) {
	<-time.After(takes)
	b.list(uid, 0)
	off = make(chan struct{})
	time.AfterFunc(b.pause(b.settles), func() { b.release(uid, 0); close(off) })
	return off
}

func (b *bookedPlatform) pause(length func() time.Duration) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return length()
}

func (b *bookedPlatform) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	var cases []hardwareCase
	for i, use := range b.uses {
		c := hardwareCase{name: fmt.Sprintf("case-%d", i), nodes: use.nodes, peak: use.peak}
		if use.peak > use.nodes {
			if err := (&hardwareReleaseDriver{directory: b.dir}).openDesk(&c); err != nil {
				return nil, err
			}
		}
		c.made = func() (uids []string, err error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			for n := range b.made[i] {
				uids = append(uids, fmt.Sprintf("%d-%d", i, n))
			}
			return uids, nil
		}
		c.run = func(ctx context.Context) (string, error) { return "", b.play(ctx, i, use, c) }
		cases = append(cases, c)
	}
	return cases, nil
}

func (b *bookedPlatform) play(ctx context.Context, i int, use bookedCase, c hardwareCase) error {
	if b.crowds != nil && b.crowds(i) {
		b.crowd(1, 40*time.Minute, 10*time.Minute)
	}
	if use.nodes > 0 {
		if err := b.book(fmt.Sprintf("%d-0", i), use.nodes); err != nil {
			return err
		}
	}
	b.mu.Lock()
	b.started[i], b.running[i] = time.Now(), max(use.nodes, use.peak)
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.running, i)
	}()
	for n := range use.clusters {
		if err := b.playCluster(ctx, i, fmt.Sprintf("%d-%d", i, n), n == use.clusters-1, use, c); err != nil {
			return err
		}
	}
	if use.fails {
		return errBooked
	}
	return nil
}

func (b *bookedPlatform) playCluster(ctx context.Context, i int, uid string, last bool, use bookedCase, c hardwareCase) error {
	if use.nodes > 0 {
		if err := b.bookOnceThereIsRoom(uid, use.nodes); err != nil {
			return err
		}
		b.list(uid, use.nodes)
		b.mu.Lock()
		b.made[i]++
		b.mu.Unlock()
	}
	<-time.After(use.run)
	if last && use.peak > use.nodes {
		if err := b.growAndShrink(ctx, uid, use, c); err != nil {
			<-b.remove(uid, use.delete)
			return err
		}
	}
	switch {
	case use.nodes == 0:
	case last && use.leaves:
		go b.remove(uid, use.delete)
	default:
		// The name answers 404 now. The quota can still count it.
		b.remove(uid, use.delete)
	}
	return nil
}

// crowd is somebody else's create that takes servers from the quota for a while.
func (b *bookedPlatform) crowd(nodes int64, stays, lag time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if nodes = min(nodes, mostServers-b.onQuota()); b.foreign > 0 || nodes == 0 {
		return
	}
	b.foreign, b.unlisted = nodes, false
	time.AfterFunc(stays, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.unlisted = true
	})
	time.AfterFunc(stays+lag, func() { b.setForeign(0) })
}

func (b *bookedPlatform) growAndShrink(ctx context.Context, uid string, use bookedCase, c hardwareCase) error {
	turn := hardwareturn.At(c.desk.Dir)
	if err := turn.Grow(ctx); err != nil {
		return err
	}
	// Somebody else can take the server between the grant and this. The real test
	// would fail its scale then, which this one leaves out. Without anybody else
	// the granted servers have to be there.
	grow := b.book
	if b.pause(func() time.Duration { return time.Duration(b.foreign) }) > 0 {
		grow = b.bookOnceThereIsRoom
	}
	if err := grow(uid, use.peak); err != nil {
		return err
	}
	b.list(uid, use.peak)
	b.grown++
	<-time.After(use.run)
	b.list(uid, use.nodes)
	time.AfterFunc(b.pause(b.settles), func() { b.shrunk(uid, use.nodes) })
	if err := turn.Shrink(); err != nil {
		return err
	}
	<-time.After(use.run)
	return nil
}

// shrunk lets go of a pool's servers, unless its whole cluster is off by now.
func (b *bookedPlatform) shrunk(uid string, nodes int64) {
	b.mu.Lock()
	left := min(b.booked[uid], nodes)
	b.mu.Unlock()
	b.release(uid, left)
}

func (b *bookedPlatform) capacity(context.Context, bool) (hardwareCapacity, error) {
	if b.unread != nil {
		if err := b.unread(); err != nil {
			return hardwareCapacity{}, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	room := max(0, mostServers-b.foreign-b.onQuota())
	c := hardwareCapacity{QuotaHeadroom: &room, Budget: mostServers, Pools: []hardwarePoolCapacity{{Required: mostServers, Free: b.free()}}}
	if c.Pools[0].Free < mostServers {
		return c, errHardwareCapacityInsufficient
	}
	return c, nil
}

func (b *bookedPlatform) free() int64 { return max(0, poolServers-b.others-b.taken) }

func (b *bookedPlatform) setForeign(nodes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.foreign = nodes
}

func (b *bookedPlatform) usage(context.Context) (projectUsage, error) {
	u := projectUsage{at: time.Now()}
	if b.failures != nil {
		if err := b.failures(); err != nil {
			return u, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	u.shared = b.shared
	if b.foreign > 0 && !b.unlisted && !b.shared {
		u.clusters = append(u.clusters, projectCluster{uid: "foreign", nodes: b.foreign, foreign: true})
	}
	for uid, nodes := range b.listed {
		u.clusters = append(u.clusters, projectCluster{uid: uid, nodes: nodes})
	}
	if b.silent == nil || !b.silent() {
		u.used = new(b.onQuota() + b.foreign)
	}
	return u, nil
}

func (b *bookedPlatform) passed(releaseStep, string) error         { return nil }
func (b *bookedPlatform) sweep(context.Context, releaseStep) error { return nil }

// watch varies other tenants' server usage. With prompt enabled, it fails a run
// that leaves capacity unused for longer than patience, including a run that
// never starts a case.
func (b *bookedPlatform) watch(ctx context.Context, prompt bool, patience time.Duration) {
	for minute := 0; ; minute++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		b.mu.Lock()
		if minute%90 == 0 {
			b.others = b.random.Int64N(5)
		}
		if prompt {
			b.requirePrompt(patience)
		}
		b.mu.Unlock()
	}
}

// strangers create and delete a cluster in the project now and then. The quota
// goes on counting it for a while after it's gone from the list.
func (b *bookedPlatform) strangers(ctx context.Context, between func(least, most time.Duration) time.Duration) {
	for {
		wait := b.pause(func() time.Duration { return between(20*time.Minute, 5*time.Hour) })
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		stays := b.pause(func() time.Duration { return between(5*time.Minute, time.Hour) })
		lag := b.pause(func() time.Duration { return between(time.Second, 20*time.Minute) })
		b.crowd(1+int64(wait%2), stays, lag)
	}
}

func (b *bookedPlatform) requirePrompt(patience time.Duration) {
	held, idle := b.foreign, len(b.running) == 0
	for _, nodes := range b.running {
		held += nodes
	}
	for uid, nodes := range b.booked {
		var i, n int
		if _, err := fmt.Sscanf(uid, "%d-%d", &i, &n); err != nil {
			b.t.Fatal(err)
		}
		if _, runs := b.running[i]; !runs {
			held += nodes
		}
	}
	var largest int64
	whole := false // a case that needs every server waits or runs, and the smaller ones wait for it
	for i, use := range b.uses {
		_, runs := b.running[i]
		whole = whole || use.nodes == mostServers && (runs || b.started[i].IsZero())
		if b.started[i].IsZero() {
			largest = max(largest, use.nodes)
		}
	}
	for i, use := range b.uses {
		free := b.free() >= use.nodes
		if idle { // the largest case goes first, and wants the declared pool free
			free = b.free() >= mostServers && held+largest <= mostServers
		}
		switch {
		case !b.started[i].IsZero() || held+use.nodes > mostServers || !free || whole && use.nodes > 0 && use.nodes < mostServers:
			delete(b.fits, i)
		case b.fits[i].IsZero():
			b.fits[i] = time.Now()
		case time.Since(b.fits[i]) > patience:
			b.t.Errorf("seed %d: case %d needs %d servers, had room for %s and didn't start", b.seed, i, use.nodes, time.Since(b.fits[i]))
			b.fits[i] = time.Now()
		}
	}
}

func newBookedPlatform(t *testing.T, uses []bookedCase) *bookedPlatform {
	t.Helper()
	return &bookedPlatform{t: t, uses: uses, random: rand.New(rand.NewPCG(1, 1)),
		settles: func() time.Duration { return 30 * time.Second }, wipes: func() time.Duration { return 0 },
		booked: map[string]int64{}, listed: map[string]int64{}, made: map[int]int{}, running: map[int]int64{}, started: map[int]time.Time{}, fits: map[int]time.Time{}}
}

func (b *bookedPlatform) schedule(ctx context.Context) error {
	pool := hardwarePool{runner: b, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
	pool.run(ctx, []releaseStep{coreStep})
	return pool.stopped
}

// TestTheRunNeverHoldsMoreThanItsCap varies execution order, cluster sizes, and
// platform behavior by seed. A server counts from creation until quota usage
// drops after deletion. A third of the seeds simulate competing tenants on the
// same quota. Another third omit usage from some quota readings.
func TestTheRunNeverHoldsMoreThanItsCap(t *testing.T) {
	t.Parallel()
	const seeds, shards = 300, 6
	for shard := range uint64(shards) {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			dir, full, refused := t.TempDir(), 0, 0
			for seed := shard; seed < seeds; seed += shards {
				b := playBooked(t, dir, seed)
				if b.peak == mostServers {
					full++
				}
				refused += b.refused
			}
			if shard%3 == 1 && refused == 0 {
				t.Error("somebody else's server never took a case's room, so this shows nothing about it")
			}
			if full < seeds/shards/2 {
				t.Errorf("only %d of %d runs ever used the whole cap", full, seeds/shards)
			}
		})
	}
}

// playBooked runs one seed, and returns its platform.
func playBooked(t *testing.T, dir string, seed uint64) (b *bookedPlatform) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		r := rand.New(rand.NewPCG(seed, 7))
		between := func(least, most time.Duration) time.Duration {
			return least + time.Duration(r.Int64N(int64(most-least)))
		}
		plain := seed%2 == 0
		b = newBookedPlatform(t, nil)
		for range 6 + r.IntN(7) {
			use := bookedCase{nodes: r.Int64N(4), clusters: 1, run: between(2*time.Minute, 5*time.Hour), delete: between(time.Minute, 150*time.Minute)}
			switch kind := r.IntN(5); {
			case plain:
			case kind == 0:
				use.clusters = 2 + r.IntN(3)
			case kind < 3 && use.nodes > 0:
				use.peak = min(mostServers, use.nodes+1+r.Int64N(2))
			case kind == 3:
				use.leaves = true
			}
			b.uses = append(b.uses, use)
		}
		b.seed, b.dir, b.random = seed, dir, r
		b.wipes = func() time.Duration { return between(time.Minute, 2*time.Hour) }
		b.settles = func() time.Duration { return between(time.Second, 90*time.Minute) }
		patience := 3 * capacityRecheck
		switch seed % 3 {
		case 1:
			b.shared = seed%4 < 2 // somebody else is in another project
			crowded := map[int]bool{}
			b.crowds = func(i int) bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				first := !crowded[i]
				crowded[i] = true
				return first && (int(seed)+i)%5 == 0
			}
		case 2:
			// For a while every few hours the quota doesn't say what it counts.
			begin, every := time.Now(), between(2*time.Hour, 6*time.Hour)
			b.silent = func() bool { return time.Since(begin)%every > every-50*time.Minute }
			patience += 50 * time.Minute
		}
		defer platformEnds()
		ctx, cancel := context.WithTimeout(t.Context(), 1000*time.Hour)
		defer cancel()
		go b.watch(ctx, plain, patience)
		if b.crowds != nil {
			go b.strangers(ctx, between)
		}
		if err := b.schedule(ctx); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
		if len(b.started) != len(b.uses) {
			t.Errorf("seed %d: %d of %d cases ran", seed, len(b.started), len(b.uses))
		}
	})
	return b
}

// platformEnds lets the platform's own timers run out.
func platformEnds() { <-time.After(3000 * time.Hour) }

// wholeCap are two cases that can only run one after the other.
func wholeCap() []bookedCase {
	whole := bookedCase{nodes: 3, clusters: 1, run: time.Hour, delete: 40 * time.Minute}
	return []bookedCase{whole, whole}
}

func TestSlowReleases(t *testing.T) {
	t.Parallel()
	never := func() time.Duration { return 1000 * time.Hour }
	for name, tc := range map[string]struct {
		change func(*bookedPlatform)
		says   string        // the failure that stops the run
		after  time.Duration // from the first case's end
	}{
		"the quota lets go after 1 h 45": {change: func(b *bookedPlatform) {
			b.settles = func() time.Duration { return 105 * time.Minute }
		}},
		"a delete of 2 h 30 goes on after the case, and the quota lets go 30 s later": {change: func(b *bookedPlatform) {
			b.uses[0].leaves, b.uses[0].delete = true, 150*time.Minute
			b.uses[1].leaves, b.uses[1].delete = true, 150*time.Minute
		}},
		"servers are wiped for 2 h 10": {change: func(b *bookedPlatform) {
			b.others = 5
			b.wipes = func() time.Duration { return 130 * time.Minute }
		}},
		"the quota never lets go": {change: func(b *bookedPlatform) { b.settles = never },
			says: "still counts 3 nodes of case-", after: hardwareturn.ReleaseLimit},
		"the quota never lets go after a delete of 2 h 30": {change: func(b *bookedPlatform) {
			b.uses[0].leaves, b.uses[0].delete = true, 150*time.Minute
			b.uses[1].leaves, b.uses[1].delete = true, 150*time.Minute
			b.settles = never
		}, says: "still counts 3 nodes of case-", after: 150*time.Minute + hardwareturn.ReleaseLimit},
		"the cluster never goes": {change: func(b *bookedPlatform) {
			b.uses[0].leaves, b.uses[0].delete = true, never()
			b.uses[1].leaves, b.uses[1].delete = true, never()
		}, says: "a cluster of case-", after: goneLimit},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBookedPlatform(t, wholeCap())
				tc.change(b)
				defer platformEnds()
				begin := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Hour)
				err := b.schedule(ctx)
				took := time.Since(begin)
				cancel()
				if tc.says == "" {
					if err != nil || len(b.started) != 2 {
						t.Errorf("%d of 2 cases ran: %v", len(b.started), err)
					}
					return
				}
				if !errors.Is(err, errHardwareLeftover) || !strings.Contains(err.Error(), tc.says) || len(b.started) != 1 {
					t.Errorf("%d cases started, and the run returned %v, want a stop after the first that says %q", len(b.started), err, tc.says)
				}
				end := b.uses[0].run + tc.after
				if !b.uses[0].leaves {
					end += b.uses[0].delete
				}
				if late := took - end; late < 0 || late > 2*capacityRecheck {
					t.Errorf("stopped after %s, want %s", took, end)
				}
				b.mu.Lock()
				defer b.mu.Unlock()
				if b.onQuota() != 3 {
					t.Errorf("the platform counts %d servers, so this shows nothing", b.onQuota())
				}
			})
		})
	}
}

// What one step gave back still counts when the next pool of the run starts.
func TestALaterPoolKnowsWhatAnEarlierOneGaveBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		defer platformEnds()
		b := newBookedPlatform(t, []bookedCase{wholeCap()[0]})
		b.settles = func() time.Duration { return time.Hour }
		run := hardwareRun{runner: b, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
		run.perform(t.Context(), []releaseStep{coreStep}, "")
		b.uses = []bookedCase{{nodes: 1, clusters: 1, run: time.Minute, delete: time.Minute}}
		clear(b.started)
		b.booked["earlier"], b.booked["0-0"] = b.booked["0-0"], 0
		b.settles = func() time.Duration { return 0 }
		ended := time.Now()
		time.AfterFunc(time.Hour, func() { b.release("earlier", 0) })
		run.perform(t.Context(), []releaseStep{coreStep}, "")
		if run.stopped != nil || b.started[0].Sub(ended) < time.Hour {
			t.Errorf("the second pool's case started %s after the first pool, want an hour: %v", b.started[0].Sub(ended), run.stopped)
		}
	})
}

// uncappedQuota simulates a platform where the project quota increases during
// the run.
type uncappedQuota struct {
	*bookedPlatform
	from  time.Time
	early bool // the reading of the free servers sees it first
}

func (u *uncappedQuota) lifted() error {
	if time.Now().Before(u.from) {
		return nil
	}
	return fmt.Errorf("%w: the limit is 8", errQuotaCap)
}

func (u *uncappedQuota) usage(ctx context.Context) (projectUsage, error) {
	if err := u.lifted(); err != nil && !u.early {
		return projectUsage{at: time.Now()}, err
	}
	return u.bookedPlatform.usage(ctx)
}

// A growth that waited when the run stopped is refused, even if its servers come
// free right after. Its case then cleans up with what it has.
func TestAStoppedRunLetsNothingGrow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		defer platformEnds()
		b := newBookedPlatform(t, []bookedCase{
			{nodes: 1, peak: 2, clusters: 1, run: time.Hour, delete: time.Hour},
			{nodes: 2, clusters: 1, run: 2 * time.Hour, delete: 10 * time.Minute, fails: true},
			{nodes: 1, clusters: 1, run: time.Hour, delete: time.Hour},
		})
		b.dir = dir
		err := b.schedule(t.Context())
		if !errors.Is(err, errBooked) || !errors.Is(err, hardwareturn.ErrRefused) {
			t.Errorf("the run returned %v, want the failure and the refused growth", err)
		}
		if b.peak != 3 || len(b.started) != 2 || b.grown > 0 || len(b.listed) > 0 {
			t.Errorf("%d cases started, %d grew, up to %d servers, and %v is left", len(b.started), b.grown, b.peak, b.listed)
		}
	})
}

type uncappedCapacity struct{ *uncappedQuota }

func (u uncappedCapacity) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	if err := u.lifted(); err != nil {
		return hardwareCapacity{}, err
	}
	return u.bookedPlatform.capacity(ctx, busy)
}

// TestALiftedQuotaStopsTheRun checks that the runner blocks new cases and
// growth when the quota stops enforcing the cap. Running cases can finish and
// clean up.
func TestALiftedQuotaStopsTheRun(t *testing.T) {
	t.Parallel()
	small := bookedCase{nodes: 1, clusters: 1, run: 5 * time.Hour, delete: 40 * time.Minute}
	for name, tc := range map[string]struct {
		uses     []bookedCase
		after    time.Duration
		capacity bool
		started  int
	}{
		"while cases run":            {[]bookedCase{small, small, small, small}, time.Hour, false, 3},
		"seen with the free servers": {[]bookedCase{small, small, small, small}, time.Hour, true, 3},
		"while the last case runs":   {[]bookedCase{small}, time.Hour, false, 1},
		"between two cases":          {wholeCap(), 100*time.Minute + 20*time.Second, false, 1},
		"while a case waits to grow": {[]bookedCase{{nodes: 1, peak: 2, clusters: 1, run: 2 * time.Hour, delete: time.Hour}, {nodes: 2, clusters: 1, run: 5 * time.Hour, delete: 40 * time.Minute}}, time.Hour, false, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, tc.uses)
				b.dir = dir
				lifted := &uncappedQuota{bookedPlatform: b, from: time.Now().Add(tc.after), early: tc.capacity}
				var runner hardwareRunner = lifted
				if tc.capacity {
					runner = uncappedCapacity{lifted}
				}
				pool := hardwarePool{runner: runner, report: io.Discard, keepGoing: true, journal: func(releaseProofRow, error) error { return nil }}
				pool.run(t.Context(), []releaseStep{coreStep})
				if !errors.Is(pool.stopped, errQuotaCap) || !strings.Contains(pool.stopped.Error(), "the limit is 8") {
					t.Errorf("the run returned %v, want a stop that names the quota", pool.stopped)
				}
				b.mu.Lock() // The last servers stop counting after the run.
				defer b.mu.Unlock()
				if len(b.started) != tc.started || len(b.running) > 0 || len(b.listed) > 0 {
					t.Errorf("%d cases started, want %d. %d still run, and %v is still there", len(b.started), tc.started, len(b.running), b.listed)
				}
				if b.peak > 3 || b.grown > 0 {
					t.Errorf("held %d servers, so a case grew after the quota was gone", b.peak)
				}
			})
		})
	}
}

// TestTheLastReleaseIsChecked checks that the runner waits for the last case's
// servers to stop counting against quota even when no later case needs them.
func TestTheLastReleaseIsChecked(t *testing.T) {
	t.Parallel()
	steps := []releaseStep{coreStep, {hardwareTerraform, stepSweep}}
	for name, tc := range map[string]struct {
		settles time.Duration
		stuck   bool
	}{"after an hour": {time.Hour, false}, "never": {1000 * time.Hour, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, wholeCap()[:1])
				b.settles = func() time.Duration { return tc.settles }
				begin := time.Now()
				run := hardwareRun{runner: b, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
				err := run.schedule(t.Context(), steps, "")
				if errors.Is(err, errHardwareLeftover) != tc.stuck || !tc.stuck && err != nil {
					t.Errorf("the run returned %v, want a failure = %t", err, tc.stuck)
				}
				if off := time.Since(begin) - b.uses[0].run - b.uses[0].delete; off < min(tc.settles, hardwareturn.ReleaseLimit) {
					t.Errorf("the run ended %s after its last cluster was gone", off)
				}
			})
		})
	}
}

// TestAResumeWaitsForItsEarlierServers checks that a resumed run waits for the
// previous attempt's servers to stop counting against quota. If none remain,
// the first reading is enough.
func TestAResumeWaitsForItsEarlierServers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		left  int64
		stays time.Duration
	}{"two servers": {2, 90 * time.Minute}, "nothing": {0, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, []bookedCase{{nodes: 1, clusters: 1, run: time.Hour, delete: time.Hour}})
				b.booked["earlier"] = tc.left
				begin, ledger := time.Now(), &usageLedger{}
				ledger.giveBack("the earlier attempt", "", mostServers)
				time.AfterFunc(tc.stays, func() { b.release("earlier", 0) })
				run := hardwareRun{runner: b, report: io.Discard, ledger: ledger, journal: func(releaseProofRow, error) error { return nil }}
				if err := run.schedule(t.Context(), []releaseStep{coreStep, {hardwareTerraform, stepSweep}}, ""); err != nil {
					t.Fatal(err)
				}
				if waited := b.started[0].Sub(begin); waited < tc.stays || waited > tc.stays+2*capacityRecheck || tc.left == 0 && waited > 0 {
					t.Errorf("the first case started after %s, want it at the first reading once the earlier servers were off", waited)
				}
			})
		})
	}
}

func TestAnOutageStopsTheRunAfterAnHour(t *testing.T) {
	t.Parallel()
	const minutes = time.Minute
	for name, tc := range map[string]struct {
		from, outage time.Duration
		slow         time.Duration // how long each failing reading takes
		cases        int
		usage, free  bool // which readings fail
		stops        bool
	}{
		"50 minutes":                                {from: time.Hour, outage: 50 * minutes, cases: 2, usage: true},
		"70 minutes":                                {from: time.Hour, outage: 70 * minutes, cases: 2, usage: true, stops: true},
		"70 minutes, and nothing waits":             {from: time.Hour, outage: 70 * minutes, cases: 1, usage: true},
		"70 minutes of slow failures":               {from: time.Hour, outage: 70 * minutes, slow: 6 * minutes, cases: 2, usage: true, stops: true},
		"50 minutes without the free servers":       {from: time.Hour, outage: 50 * minutes, cases: 2, free: true},
		"70 minutes without the free servers":       {from: time.Hour, outage: 70 * minutes, cases: 2, free: true, stops: true},
		"50 minutes, and nothing runs":              {from: 335 * minutes, outage: 50 * minutes, cases: 2, usage: true},
		"50 minutes of both, and nothing runs":      {from: 335 * minutes, outage: 50 * minutes, cases: 2, usage: true, free: true},
		"70 minutes of both, and nothing runs":      {from: 335 * minutes, outage: 70 * minutes, cases: 2, usage: true, free: true, stops: true},
		"70 minutes of slow failures, nothing runs": {from: 335 * minutes, outage: 70 * minutes, slow: 6 * minutes, cases: 2, usage: true, stops: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, wholeCap()[:tc.cases])
				b.uses[0].run = 5 * time.Hour
				lost, from := errors.New("connection refused"), time.Now().Add(tc.from)
				fails := func() error {
					if out := time.Since(from); out < 0 || out >= tc.outage {
						return nil
					}
					<-time.After(tc.slow)
					return lost
				}
				if tc.usage {
					b.failures = fails
				}
				if tc.free {
					b.unread = fails
				}
				err := b.schedule(t.Context())
				if stopped := errors.Is(err, errUsageUnknown) && errors.Is(err, lost); stopped != tc.stops || !stopped && err != nil {
					t.Errorf("the outage returned %v, want a stop = %t", err, tc.stops)
				}
				if errors.Is(err, errHardwareCapacityInsufficient) {
					t.Errorf("an unreadable quota passes for missing hardware: %v", err)
				}
				if want := tc.cases; !tc.stops && len(b.started) != want {
					t.Errorf("%d of %d cases ran", len(b.started), want)
				}
			})
		})
	}
}

// TestACrowdedOutCaseStartsAgain simulates another tenant taking capacity after
// the quota check. If the platform refuses the create before the case acquires
// a cluster, the case can wait and retry. An unexplained refusal fails the
// test.
func TestACrowdedOutCaseStartsAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refuse func(b *bookedPlatform) error // the first create
		stays  time.Duration
		again  bool
		fails  error
	}{
		"somebody else's server":    {func(b *bookedPlatform) error { b.crowd(1, 1000*time.Hour, 0); return b.book("0-0", 3) }, 2 * time.Hour, true, nil},
		"it stays":                  {func(b *bookedPlatform) error { b.crowd(1, 1000*time.Hour, 0); return b.book("0-0", 3) }, 9 * time.Hour, false, errHardwareCapacityInsufficient},
		"nobody else has one":       {func(*bookedPlatform) error { return errQuotaRefused }, 0, false, errQuotaRefused},
		"another failure beside it": {func(b *bookedPlatform) error { b.crowd(1, 1000*time.Hour, 0); return errBooked }, 2 * time.Hour, false, errBooked},
		"after its cluster was there": {func(b *bookedPlatform) error {
			b.mu.Lock()
			b.made[0]++
			b.mu.Unlock()
			b.crowd(1, 1000*time.Hour, 0)
			return errQuotaRefused
		}, 2 * time.Hour, false, errQuotaRefused},
		"it may have left a cluster": {func(b *bookedPlatform) error {
			b.crowd(1, 1000*time.Hour, 0)
			return errors.Join(errQuotaRefused, errHardwareLeftover)
		}, 2 * time.Hour, false, errHardwareLeftover},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, wholeCap()[:1])
				tries, begin := 0, time.Now()
				report := &heldReport{}
				runner := firstTry{b, func(ctx context.Context, run func(context.Context) (string, error)) (string, error) {
					if tries++; tries > 1 {
						return run(ctx)
					}
					err := tc.refuse(b)
					time.AfterFunc(tc.stays, func() { b.setForeign(0) })
					return "", err
				}}
				pool := hardwarePool{runner: runner, report: report, journal: func(releaseProofRow, error) error { return nil }}
				pool.run(t.Context(), []releaseStep{coreStep})
				if tc.again {
					if waited := b.started[0].Sub(begin); pool.stopped != nil || tries != 2 || waited < tc.stays || waited > tc.stays+2*capacityRecheck {
						t.Errorf("try %d started after %s: %v", tries, waited, pool.stopped)
					}
					if !strings.Contains(report.String(), "somebody else's server took its room") {
						t.Errorf("the report doesn't say why the case started again:\n%s", report.String())
					}
					return
				}
				if !errors.Is(pool.stopped, tc.fails) || tries != 1 {
					t.Errorf("after %d tries the run returned %v, want %v", tries, pool.stopped, tc.fails)
				}
			})
		})
	}
}

// firstTry stands between the runner and its cases.
type firstTry struct {
	*bookedPlatform
	try func(context.Context, func(context.Context) (string, error)) (string, error)
}

func (f firstTry) cases(ctx context.Context, step releaseStep) ([]hardwareCase, error) {
	cases, err := f.bookedPlatform.cases(ctx, step)
	for i := range cases {
		run := cases[i].run
		cases[i].run = func(ctx context.Context) (string, error) { return f.try(ctx, run) }
	}
	return cases, err
}

// TestSomebodyElsesServerIsAWait checks that a case waits for capacity used
// outside the run. The runner reports the reason without passing or immediately
// failing the case.
func TestSomebodyElsesServerIsAWait(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stays time.Duration
		fails bool
	}{"two hours": {2 * time.Hour, false}, "longer than the run waits": {serverWait + time.Hour, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, wholeCap()[:1])
				b.foreign = 1
				begin := time.Now()
				time.AfterFunc(tc.stays, func() { b.setForeign(0) })
				report := &heldReport{}
				pool := hardwarePool{runner: b, report: report, journal: func(releaseProofRow, error) error { return nil }}
				pool.run(t.Context(), []releaseStep{coreStep})
				if !strings.Contains(report.String(), "The project has 1 nodes in clusters that this run didn't make.") {
					t.Errorf("the report doesn't say what the case waited for:\n%s", report.String())
				}
				if tc.fails {
					if !errors.Is(pool.stopped, errHardwareCapacityInsufficient) || !strings.Contains(pool.stopped.Error(), "didn't make have 1 of the project's nodes") || time.Since(begin) < serverWait {
						t.Errorf("after %s the run returned %v", time.Since(begin), pool.stopped)
					}
					return
				}
				if waited := b.started[0].Sub(begin); pool.stopped != nil || waited < tc.stays || waited > tc.stays+2*capacityRecheck {
					t.Errorf("the case started after %s: %v", waited, pool.stopped)
				}
			})
		})
	}
}

// A growth waits as long for somebody else's server, and then fails its scale.
func TestAGrowthGivesUpOnSomebodyElsesServer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		defer platformEnds()
		b := newBookedPlatform(t, []bookedCase{{nodes: 1, peak: 3, clusters: 1, run: time.Hour, delete: time.Hour}})
		b.dir = dir
		time.AfterFunc(30*time.Minute, func() { b.setForeign(1) })
		begin := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Hour)
		defer cancel()
		err := b.schedule(ctx)
		if waited := time.Since(begin) - b.uses[0].run - b.uses[0].delete; !errors.Is(err, hardwareturn.ErrRefused) || waited < serverWait || waited > serverWait+3*capacityRecheck {
			t.Errorf("after %s the growth ended with %v", waited, err)
		}
	})
}

// TestACancelledRunWithAWaitingGrowthEnds checks that a cancelled run waits for
// cleanup without spinning. A busy loop would prevent the virtual clock from
// advancing.
func TestACancelledRunWithAWaitingGrowthEnds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		defer platformEnds()
		b := newBookedPlatform(t, []bookedCase{{nodes: 1, peak: 3, clusters: 1, run: time.Hour, delete: time.Hour}})
		b.dir = dir
		time.AfterFunc(30*time.Minute, func() { b.setForeign(1) })
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Hour)
		defer cancel()
		if err := b.schedule(ctx); !errors.Is(err, context.DeadlineExceeded) || len(b.listed) > 0 {
			t.Errorf("the cancelled run returned %v and left %v", err, b.listed)
		}
	})
}

// TestAnotherProjectsServersAreNoLeftover simulates another project holding
// servers past the release timeout on a shared quota. The runner must wait for
// capacity without reporting a cleanup failure.
func TestAnotherProjectsServersAreNoLeftover(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stays  time.Duration
		cases  int
		shared bool
		fails  error
	}{
		"four hours":                 {4 * time.Hour, 2, true, nil},
		"longer than the run waits":  {20 * time.Hour, 2, true, errHardwareCapacityInsufficient},
		"after the last case":        {20 * time.Hour, 1, true, nil},
		"on the project's own quota": {20 * time.Hour, 2, false, errHardwareLeftover},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				defer platformEnds()
				b := newBookedPlatform(t, wholeCap()[:tc.cases])
				b.shared = tc.shared
				b.settles = func() time.Duration { return 10 * time.Second }
				begin, ends := time.Now(), b.uses[0].run+b.uses[0].delete
				time.AfterFunc(ends+20*time.Second, func() { b.crowd(3, 0, tc.stays) })
				report := &heldReport{}
				run := hardwareRun{runner: b, report: report, journal: func(releaseProofRow, error) error { return nil }}
				err := run.schedule(t.Context(), []releaseStep{coreStep, {hardwareTerraform, stepSweep}}, "")
				if !errors.Is(err, tc.fails) || tc.fails == nil && err != nil || tc.shared && errors.Is(err, errHardwareLeftover) {
					t.Errorf("the run returned %v, want %v\n%s", err, tc.fails, report.String())
				}
				if second := b.started[1]; tc.fails == nil && tc.cases == 2 && second.Sub(begin) < ends+tc.stays {
					t.Errorf("the second case started after %s, so nothing was in its way", second.Sub(begin))
				}
				if tc.fails == nil && len(b.started) != tc.cases {
					t.Errorf("%d of %d cases ran", len(b.started), tc.cases)
				}
			})
		})
	}
}

// TestASteadyNeighborDelaysNoRelease keeps one server in use by another
// project. A drop in quota usage still confirms a release, so the run needn't
// wait two hours per release.
func TestASteadyNeighborDelaysNoRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		defer platformEnds()
		two := bookedCase{nodes: 2, clusters: 1, run: time.Hour, delete: 40 * time.Minute}
		b := newBookedPlatform(t, []bookedCase{two, two})
		b.shared, b.foreign = true, 1
		report, begin := &heldReport{}, time.Now()
		run := hardwareRun{runner: b, report: report, journal: func(releaseProofRow, error) error { return nil }}
		if err := run.schedule(t.Context(), []releaseStep{coreStep, {hardwareTerraform, stepSweep}}, ""); err != nil {
			t.Fatal(err)
		}
		if took, most := time.Since(begin), 2*(two.run+two.delete)+4*capacityRecheck; took > most {
			t.Errorf("the run took %s, want at most %s\n%s", took, most, report.String())
		}
		if !strings.Contains(report.String(), "The organization's quota counts 1 nodes of other projects.") {
			t.Errorf("the report doesn't name the other projects:\n%s", report.String())
		}
	})
}
