package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type blockedCapacity struct {
	landscape
	reading, failed chan struct{}
	started         atomic.Int32
}

func (b *blockedCapacity) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	if busy {
		close(b.reading)
		<-b.failed
		synctest.Wait()
	}
	return b.landscape.capacity(ctx, busy)
}

func (b *blockedCapacity) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	return []hardwareCase{{name: "first", nodes: 1, run: func(context.Context) (string, error) {
		<-b.reading
		close(b.failed)
		return "", errNewBuild
	}}, {name: "second", nodes: 1, run: func(context.Context) (string, error) {
		b.started.Add(1)
		return "", nil
	}}}, nil
}

func TestAdmissionFailureDuringRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &blockedCapacity{landscape: landscape{budget: 3}, reading: make(chan struct{}), failed: make(chan struct{})}
		if _, err := runHardwareStep(t.Context(), b, coreStep); !errors.Is(err, errNewBuild) || b.started.Load() != 0 {
			t.Errorf("failure %v, later starts %d", err, b.started.Load())
		}
	})
}

func TestAdmissionWait(t *testing.T) {
	for _, delay := range []time.Duration{15 * time.Minute, 130 * time.Minute, serverWait + time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			l := &landscape{budget: 3, free: func() int64 {
				if time.Since(start) < delay {
					return 0
				}
				return 3
			}}
			var report bytes.Buffer
			pool := hardwarePool{runner: l, journal: (&scriptedRun{}).journal, report: &report}
			pool.run(t.Context(), []releaseStep{coreStep})
			if !strings.Contains(report.String(), "3h0m0s") {
				t.Errorf("no wait report: %s", report.String())
			}
			if delay > serverWait {
				if !errors.Is(pool.stopped, errHardwareCapacityInsufficient) || time.Since(start) != serverWait || len(l.runs) > 0 {
					t.Errorf("wait expired after %s, ran %v: %v", time.Since(start), l.runs, pool.stopped)
				}
			} else if pool.stopped != nil || len(l.runs) != 1 || l.runs[0].start.Sub(start) != delay {
				t.Errorf("started before servers were free: %v, %v", l.runs, pool.stopped)
			}
		})
	}
}

func TestAdmissionSignIns(t *testing.T) {
	t.Chdir("../../..")
	var mints, quotas, versions atomic.Int32
	quota := hardwareQuotaHTTP(t, "3")
	d := hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mints.Add(1)
		} else if strings.HasSuffix(r.URL.Path, "/versions") {
			versions.Add(1)
			_, _ = fmt.Fprint(w, `{"versions":[{"version":1,"status":"available"},{"version":2,"status":"available"}]}`)
			return
		} else {
			quotas.Add(1)
		}
		quota.ServeHTTP(w, r)
	}), 0, platformEmptyShareTypePage)
	d.do[pipelineScopeProject] = "other"
	d.do[hardwareNodeBudget] = "3"
	d.steps = []releaseStep{fixtureStep(stepPipelineShared)}
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", strings.TrimSpace(string(readFile(t, "ci/real-api/api-version"))))
	if err := d.prepare(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if versions.Load() != 1 || d.api == nil {
		t.Error("prepare did not read versions with the shared client")
	}
	for _, stage := range []string{stepPipelineShared, stepPipelineRecovery, stepPipelineTokens, stepRest} {
		if _, err := d.cases(t.Context(), fixtureStep(stage)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.capacity(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if mints.Load() > 3 || quotas.Load() != 2 {
		t.Errorf("before first case: %d sign-ins, %d quota reads", mints.Load(), quotas.Load())
	}
	before := mints.Load()
	for range 3 {
		if _, err := d.capacity(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	if mints.Load() != before || quotas.Load() != 5 {
		t.Errorf("three busy readings: %d new sign-ins, %d total quota reads", mints.Load()-before, quotas.Load())
	}
}

func TestAdmissionRestRequiresNodes(t *testing.T) {
	for _, line := range []string{"SKIP  pool metadata growth   no server", "SKIP pool metadata no worker", "PASS real/full-everything-pool-grow-state"} {
		d := hardwarePlatformDriver(t, 3, 0)
		evidenceMake(t, d, "#!/bin/sh\necho '"+line+"'\n")
		row, err := runHardwareStep(t.Context(), d, fixtureStep(stepRest))
		if err == nil || !qualifiesForHardwareWait(row) {
			t.Errorf("%s: %v, %v", line, row, err)
		}
	}
}

func TestAdmissionDeadline(t *testing.T) {
	for _, hours := range []int{5, 6} {
		d, _ := evidenceDriver(t)
		if hours != 5 {
			d.do["K0RDENT_OPERATION_TIMEOUT"] = fmt.Sprintf("%dh", hours)
		}
		d.do["ACC_REAL_PIPELINE_WAIT_SECONDS"] = "1"
		evidenceMake(t, d, "#!/bin/sh\necho \"$K0RDENT_OPERATION_TIMEOUT $ACC_REAL_PIPELINE_CREATE_TIMEOUT $ACC_REAL_PIPELINE_WAIT_SECONDS $*\" >$RELEASE_PROOF_DIR/args\ncat <<'END'\n"+upgradePassLog()+"END\n")
		if err := d.runHardwareUpgrade(t.Context(), upgradeStep); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(d.directory + "/args")
		if err != nil || !strings.HasPrefix(string(raw), fmt.Sprintf("%dh %dh %d ", hours, hours, 3600*hours)) || !strings.Contains(string(raw), fmt.Sprintf("-timeout %dh", 8*hours)) {
			t.Errorf("deadline %dh, %s %v", hours, raw, err)
		}
	}
}

type quotaLandscape struct{ landscape }

func (q *quotaLandscape) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	c, err := q.landscape.capacity(ctx, busy)
	c.QuotaHeadroom = &c.Budget
	return c, err
}

func TestAdmissionPermanentLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &quotaLandscape{landscape{budget: 3}}
		p := hardwarePool{runner: l, report: io.Discard, ledger: countedLedger(2), limit: 3, waiting: []pooledCase{{hardwareCase: hardwareCase{name: stepStorage, nodes: 4}}}}
		start := time.Now()
		if err := p.measure(t.Context()); !errors.Is(err, errHardwareCapacityInsufficient) || time.Since(start) != 0 {
			t.Fatalf("above the declared limit, waited %s: %v", time.Since(start), err)
		}
	})
}

func TestAdmissionScopeDeadline(t *testing.T) {
	d, _ := evidenceDriver(t)
	if d.do["K0RDENT_OPERATION_TIMEOUT"] != "5h" || d.do["ACC_REAL_PIPELINE_WAIT_SECONDS"] != "18000" {
		t.Error("provisioning and cleanup do not receive the operation deadline before Make")
	}
}

// countedLedger is a run whose finished case left nodes on the quota.
func countedLedger(nodes int64) *usageLedger {
	l := &usageLedger{}
	l.update(nothingUsed(), nil)
	l.giveBack("finished", "finished", nodes)
	return l
}

// countedLandscape still counts used nodes for the project, although its shared
// pool may have any number of free servers.
type countedLandscape struct {
	landscape
	used     int64
	clusters []projectCluster
	err      error
}

func (c *countedLandscape) usage(context.Context) (projectUsage, error) {
	return projectUsage{at: time.Now(), used: &c.used, clusters: c.clusters}, c.err
}

func TestAdmissionRetainsUnreleased(t *testing.T) {
	t.Parallel()
	l := &countedLandscape{landscape: landscape{budget: 3}, used: 2}
	p := hardwarePool{runner: l, report: io.Discard, ledger: countedLedger(2), limit: 3, waiting: []pooledCase{{hardwareCase: hardwareCase{name: "small", nodes: 1}}}}
	if err := p.measure(t.Context()); err != nil || p.inUse() != 2 {
		t.Fatalf("before starting on the one free server, %d in use: %v", p.inUse(), err)
	}
}

func TestAdmissionPendingRelease(t *testing.T) {
	t.Parallel()
	// Case A is running. Case B has finished, but its server still counts against
	// quota. No other servers are in use.
	own := func() ([]string, error) { return []string{"a"}, nil }
	l := &countedLandscape{landscape: landscape{budget: 3}}
	p := hardwarePool{runner: l, report: io.Discard, ledger: &usageLedger{}, limit: 3, running: 1,
		active: []*activeCase{{pooledCase: pooledCase{hardwareCase: hardwareCase{name: "A", nodes: 1, made: own}}, holds: 1, started: time.Now()}}}
	next := pooledCase{hardwareCase: hardwareCase{name: "next", nodes: 2}}
	p.readUsage(t.Context())
	p.ledger.giveBack("B", "B", 1)
	check := func(why string, want bool) {
		t.Helper()
		fits, short := p.fitsBeside(p.observe(t.Context()), next)
		if fits != want || short == want || (p.inUse() == 1) != want {
			t.Errorf("%s: fits %t, short %t, %d in use, want admission %t", why, fits, short, p.inUse(), want)
		}
	}
	l.used = 1
	check("only B counts, since A has no cluster yet", false)
	l.used, l.clusters = 2, []projectCluster{{uid: "a", nodes: 1}}
	check("A's cluster and B's server count", false)
	l.used, l.err = 1, errors.New("lost reading")
	check("nothing can be read", false)
	l.err = nil
	check("only A's cluster counts", true)
}

func TestPrepareSharedVersions(t *testing.T) {
	t.Chdir("../../..")
	for _, tc := range []struct {
		name, step, second string
		wantPages          int32
		refuse             bool
	}{
		{"one", stepPipelineShared, "deprecated", 2, true},
		{"two", stepPipelineShared, "available", 2, false},
		{"one, for the refused version alone", stepPipelineTokens, "deprecated", 2, true},
		{"without shared", stepPipelineCore, "deprecated", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages atomic.Int32
			quota := hardwareQuotaHTTP(t, "3")
			d := hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/regions/region-a/compute/cluster-types/chosen" {
					_, _ = fmt.Fprint(w, `{"id":"chosen","status":"available","nodePools":[
						{"id":"control-plane","role":"control-plane","nodeCountDefault":1,"machineType":"/machine-types/gpu"},
						{"id":"workers","role":"worker","nodeCountDefault":1,"machineType":"/machine-types/gpu"}]}`)
					return
				}
				if r.URL.Path != "/v1/regions/region-a/compute/cluster-types/chosen/versions" {
					quota.ServeHTTP(w, r)
					return
				}
				offset := pages.Add(1) - 1
				if offset > 1 || r.URL.Query().Get("offset") != fmt.Sprint(offset) {
					http.Error(w, "wrong page", http.StatusBadRequest)
					return
				}
				status := "available"
				if offset == 1 {
					status = tc.second
				}
				_, _ = fmt.Fprintf(w, `{"versions":[{"version":%d,"status":%q}],"offset":%d,"limit":1,"totalCount":2}`, offset+1, status, offset)
			}), 0, platformEmptyShareTypePage)
			d.do[pipelineScopeProject] = "other"
			d.do[hardwareNodeBudget] = "3"
			d.do["ACC_REAL_CLUSTER_TYPE"] = "chosen"
			d.steps = []releaseStep{upgradeStep, fixtureStep(tc.step)}
			t.Setenv("REAL_API_KUBE_CONTEXT", "")
			t.Setenv("REAL_API_VERSION", strings.TrimSpace(string(readFile(t, "ci/real-api/api-version"))))
			err := d.prepare(t.Context(), nil)
			if (err != nil) != tc.refuse || err != nil && !strings.Contains(err.Error(), "1 available") || pages.Load() != tc.wantPages {
				t.Errorf("prepare read %d pages, error %v", pages.Load(), err)
			}
		})
	}
}

// Every child that creates a cluster after a delete waits as long as the runner,
// whatever the environment says.
func TestChildrenWaitForTheQuotaAsLongAsTheRunner(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.do[pipelineQuotaWait] = "1m"
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.2")
	evidenceMake(t, d, "#!/bin/sh\necho \"$ACC_REAL_PIPELINE_QUOTA_WAIT $*\" >>$RELEASE_PROOF_DIR/waits\n")
	want := serverWait.String()
	for name, start := range map[string]func() error{
		"pipeline": func() error {
			return d.runPipelineTest(t.Context(), coreStep, hardwareCase{name: pipelineTestPrefix + "AdoptBeforeDestroy"})
		},
		"upgrade": func() error { return d.runHardwareUpgrade(t.Context(), upgradeStep) },
	} {
		if err := start(); err == nil {
			t.Fatalf("the %s passed without any result", name)
		}
	}
	lines := strings.Split(strings.TrimSpace(string(readFile(t, d.directory+"/waits"))), "\n")
	argument := 0
	for _, line := range lines {
		if !strings.HasPrefix(line, want+" ") {
			t.Errorf("a child was called with %q, want a wait of %s", line, want)
		}
		if strings.Contains(line, " "+pipelineQuotaWait+"="+want) {
			argument++
		}
	}
	if len(lines) != 2 || argument != 1 {
		t.Errorf("the children got %q", lines)
	}
}
