package provider

import (
	"context"
	"testing"
	"time"
)

// Under `keep`, the wait gives back the last tenth of the create's budget, at
// most keptFillReserveMax, so a kept create records what it kept before the
// user's deadline. Without `keep`, or without a deadline, nothing changes.
func TestAKeptCreateReservesTheEndOfItsBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		keep    bool
		reserve time.Duration
	}{
		{name: "a tenth of a short budget", budget: time.Second, keep: true, reserve: 100 * time.Millisecond},
		{name: "capped on a long budget", budget: 2 * time.Hour, keep: true, reserve: keptFillReserveMax},
		{name: "nothing without keep", budget: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent, cancel := context.WithTimeout(context.Background(), tc.budget)
			defer cancel()
			end, _ := parent.Deadline()
			ctx, release := keptFillReserve(parent, tc.keep)
			defer release()
			got, ok := ctx.Deadline()
			if !ok {
				t.Fatal("the wait lost its deadline")
			}
			// The budget left shrinks a little before the reserve is taken.
			if held := end.Sub(got); held > tc.reserve || held < tc.reserve-10*time.Millisecond {
				t.Errorf("reserve = %s, want %s", held, tc.reserve)
			}
		})
	}
	ctx, release := keptFillReserve(context.Background(), true)
	defer release()
	if _, ok := ctx.Deadline(); ok {
		t.Error("a create without a deadline gained one")
	}
}
