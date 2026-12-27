package realapi

import (
	"strings"
	"testing"
)

func TestScaleNeedsReservation(t *testing.T) {
	const reason = `node pool "workers" has no reservation and 2 existing node(s); scale-up without a reservation is only supported when the pool has zero nodes`
	const quota = "Error: Could not scale the cluster\n\nThe platform answered 422 Unprocessable Entity.\n\nQuota exceeded."
	const refusal = "Error: Could not scale the cluster\n\nThe platform answered 422 Unprocessable Entity.\n\n" + reason
	for _, tc := range []struct {
		name    string
		workers int
		log     string
		skip    bool
	}{
		{"existing pool", 2, refusal, true},
		{"wrapped output", 2, "│ " + strings.ReplaceAll(refusal, "scale-up without", "scale-up\n│ without"), true},
		{"wrong node count", 1, refusal, false},
		{"empty pool", 0, refusal, false},
		{"reason in warning", 2, quota + "\n\nWarning: Previous attempt\n" + reason, false},
		{"reason in unrelated error", 2, quota + "\n\nError: Could not update the cluster\n" + reason, false},
		{"reason outside box", 2, "╷\n│ " + quota + "\n╵\n" + reason, false},
		{"quoted error", 2, "Warning: Previous attempt: " + refusal, false},
		{"warning before refusal", 2, "Warning: Deprecated argument\n\n" + refusal, true},
		{"another error", 2, refusal + "\nError: Could not update the cluster", false},
		{"partial write", 2, refusal + "\nWarning: Part of the update was sent", false},
		{"wrong status", 2, strings.Replace(refusal, "422", "500", 1), false},
		{"wrong operation", 2, strings.Replace(refusal, "scale", "delete", 1), false},
		{"incidental output", 2, "Refreshing reservation...\nError: connection timed out", false},
		{"reservation service down", 2, "Error: Could not scale the cluster\nThe platform answered 503 Service Unavailable.\nreservation service unavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scaleNeedsReservation(tc.workers, tc.log); got != tc.skip {
				t.Fatalf("skip = %v, want %v", got, tc.skip)
			}
		})
	}
}
