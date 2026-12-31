package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

type quotaUsageFixture struct {
	*landscape
	missing bool
}

func (q *quotaUsageFixture) usage(context.Context) (projectUsage, error) {
	u := nothingUsed()
	if q.missing {
		u.used = nil
	}
	return u, nil
}

func TestGrowthWaitsWhenQuotaOmitsUsage(t *testing.T) {
	t.Parallel()
	runner := &quotaUsageFixture{landscape: &landscape{budget: 3}}
	desk := &hardwareturn.Desk{Dir: t.TempDir()}
	c := &activeCase{
		pooledCase: pooledCase{hardwareCase: hardwareCase{name: "grow", nodes: 1, peak: 2, desk: desk}},
		holds:      1, request: &hardwareturn.Request{Peak: true},
	}
	p := hardwarePool{runner: runner, report: io.Discard, active: []*activeCase{c},
		ledger: &usageLedger{}, running: 1, limit: 3, poolCount: 1}
	if p.spare = p.observe(t.Context()); p.spare < 1 {
		t.Fatalf("the fake reported %d spare servers, want room to grow", p.spare)
	}
	p.recheck = time.Now().Add(capacityRecheck)
	runner.missing = true
	if p.readUsage(t.Context()) {
		t.Fatal("the quota read accepted a missing used count")
	}
	if pending := p.growWaiting(t.Context()); !pending || c.holds != 1 {
		t.Fatalf("the missing count let the case take %d servers, pending = %t", c.holds, pending)
	}

	runner.missing = false
	p.recheck = time.Time{}
	if pending := p.growWaiting(t.Context()); pending || c.holds != 2 {
		t.Fatalf("the fresh quota reading left the case holding %d servers, pending = %t", c.holds, pending)
	}
}

func TestLedgerCountsACommittedCreateWithoutItsAnswer(t *testing.T) {
	t.Parallel()
	l := &usageLedger{}
	now := time.Now()
	running := []claimant{{name: "create", title: "create", nodes: 1}}
	// The quota counts the server, but the case has no UID from the create.
	list := []projectCluster{{uid: "unconfirmed", nodes: 1, foreign: true}}
	l.update(projectUsage{at: now, used: new(int64(1)), clusters: list}, running)
	if l.held() != 1 {
		t.Fatalf("the case's reservation hid %d servers from the budget", 1-l.held())
	}
	l.giveBack("create", "create", 1)
	l.update(projectUsage{at: now.Add(time.Minute), used: new(int64(1))}, nil)
	if l.held() != 1 {
		t.Fatalf("an inventory gap cleared the server still counted by quota: held %d", l.held())
	}
	l.update(projectUsage{at: now.Add(2 * time.Minute), used: new(int64)}, nil)
	if l.held() != 0 {
		t.Fatalf("the free server still counts against the run: held %d", l.held())
	}
}
