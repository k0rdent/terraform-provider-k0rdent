package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type capacityMessageLandscape struct {
	landscape
	unavailable bool
}

func (l *capacityMessageLandscape) usage(context.Context) (projectUsage, error) {
	if l.unavailable {
		return projectUsage{}, errors.New("quota is unavailable")
	}
	return projectUsage{at: time.Now(), used: new(int64(1))}, nil
}

func (l *capacityMessageLandscape) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	if l.unavailable {
		return hardwareCapacity{}, errors.New("free servers are unavailable")
	}
	return l.landscape.capacity(ctx, busy)
}

func TestHardwareCapacityReportsWaitingAndRecoveryBesideRunningCases(t *testing.T) {
	t.Parallel()
	var report bytes.Buffer
	l := &capacityMessageLandscape{landscape: landscape{budget: 3}}
	p := &hardwarePool{runner: l, ledger: &usageLedger{}, report: &report, running: 1}
	p.ledger.giveBack("upgrade", "upgrade", 1)
	p.observe(t.Context())
	if !strings.Contains(report.String(), "The quota still counts 1 node of upgrade") {
		t.Errorf("the first quota reading did not explain the wait: %s", &report)
	}
	p.observe(t.Context())
	p.observe(t.Context())
	l.unavailable = true
	if _, _, err := p.readFree(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.observe(t.Context())
	l.unavailable = false
	p.observe(t.Context())
	for _, message := range []string{
		"The quota still counts 1 node of upgrade",
		"The quota reading recovered.",
		"The free server reading recovered.",
	} {
		if n := strings.Count(report.String(), message); n != 1 {
			t.Errorf("wanted one %q, got %d in:\n%s", message, n, &report)
		}
	}
}
