package provider

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestTakeoverMarkInFuture(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		for _, tc := range []struct {
			name, mark string
			future     bool
		}{
			{name: "past", mark: now.Add(-time.Nanosecond).Format(takeoverTimeLayout) + "-runner"},
			{name: "present", mark: now.Format(takeoverTimeLayout) + "-runner"},
			{name: "future", mark: now.Add(time.Nanosecond).Format(takeoverTimeLayout) + "-runner", future: true},
			{name: "empty"},
			{name: "malformed", mark: "yesterday-runner"},
		} {
			if got := takeoverMarkInFuture(tc.mark); got != tc.future {
				t.Errorf("%s: got %t, want %t", tc.name, got, tc.future)
			}
		}
	})
}

func TestMarkedRowGoesWhenAnEarlyDeleteMissesTheKeptRow(t *testing.T) {
	t.Parallel()
	const uid = "uid-one"
	now := time.Now().UTC()
	older := now.Add(-2*time.Hour).Format(takeoverTimeLayout) + "-older"
	later := now.Add(-time.Hour).Format(takeoverTimeLayout) + "-later"
	future := now.Add(time.Hour).Format(takeoverTimeLayout) + "-fast-runner"
	id := plannedID{kind: networkResourceSuffix, id: "net-one"}
	for _, tc := range []struct {
		name, dropped, kept string
		want                rowConflict
	}{
		{"agreeing marks", older, later, markedRowGoes},
		{"fast clock", future, later, markedRowGoes},
		{"past mark on the dropped row", later, older, laterRowGoes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var plans plannedIDs
			plans.read(uid, tc.dropped)
			if leave, conflict := plans.drop(uid, tc.dropped, 0); leave != 0 || conflict != noConflict {
				t.Fatalf("early delete counted %d other rows with conflict %d", leave, conflict)
			}
			plans.read(uid, tc.kept)
			if conflict := plans.row(id, uid, tc.kept, true); conflict != tc.want {
				t.Errorf("kept row found conflict %d, want %d", conflict, tc.want)
			}
		})
	}
}
