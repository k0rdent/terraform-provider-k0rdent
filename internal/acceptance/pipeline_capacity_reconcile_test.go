package acceptance

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func standInBearer(context.Context) (string, error) { return "stand-in", nil }

func standInCapacityPayload(t *testing.T) map[string]any {
	t.Helper()
	pools, err := capacityPoolCounts(`{"pool":{"node_count":2}}`)
	if err != nil {
		t.Fatal(err)
	}
	return capacityPayload(standInID, "/v1/type", standInToken, pools)
}

func TestPipelineCapacityBlockerWithUncertainCreate(t *testing.T) {
	t.Parallel()
	active := capacityOwned("active", "")
	for _, tc := range []struct {
		name        string
		cleanup     []capacityStep
		wantError   string
		wantElapsed time.Duration
	}{
		{"delayed-visible", []capacityStep{capacityGet(404, ""), capacityGet(200, active), capacityDelete(204), capacityGet(404, "")}, "", 2 * time.Second},
		{"never-visible", []capacityStep{capacityGet(404, ""), capacityGet(404, ""), capacityGet(404, "")}, "", 3 * time.Second},
		{"stale-404-then-outage", []capacityStep{capacityGet(404, ""), capacityGet(503, ""), capacityGet(503, "")}, "UID unknown, last state not yet seen). Last error:", 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := append([]capacityStep{capacityGet(404, ""), capacityPost(t, 504, "")}, tc.cleanup...)
			b, clock := capacityStandIn(t, steps...)
			b.requireAbsent(t)
			requireCapacityError(t, b.create(context.Background(), standInCapacityPayload(t)), "HTTP 504")
			start := clock.now
			requireCapacityError(t, b.remove(), tc.wantError)
			if elapsed := clock.now.Sub(start); elapsed != tc.wantElapsed {
				t.Errorf("reconciliation took %s, want %s", elapsed, tc.wantElapsed)
			}
		})
	}
}

func TestPipelineCapacityBlockerAfterCreate(t *testing.T) {
	t.Parallel()
	active := capacityOwned("active", "")
	failed := capacityOwned("failed", "")
	creating := capacityOwned("creating", "")
	busy := capacityOwned("creating", "busy-execution")
	for _, tc := range []struct {
		name                 string
		created, createError string
		wait, cleanup        []capacityStep
	}{
		{"active", active, "", []capacityStep{capacityGet(200, active)},
			[]capacityStep{capacityGet(200, active), capacityDelete(204), capacityGet(404, "")}},
		{"failed", failed, "failed to create", []capacityStep{capacityGet(200, failed)},
			[]capacityStep{capacityGet(200, failed), capacityDelete(204), capacityGet(404, "")}},
		{"no-execution", creating, "didn't become active", threeCapacityReads(creating),
			[]capacityStep{capacityGet(200, creating), capacityDelete(204), capacityGet(404, "")}},
		{"known-execution", busy, "didn't become active", threeCapacityReads(busy),
			[]capacityStep{capacityGet(200, busy), capacityCancel(t, "busy-execution", 202), capacityGet(200, failed), capacityDelete(204), capacityGet(404, "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := append([]capacityStep{capacityGet(404, ""), capacityPost(t, 201, tc.created)}, tc.wait...)
			b, _ := capacityStandIn(t, append(steps, tc.cleanup...)...)
			b.requireAbsent(t)
			requireCapacityError(t, b.create(context.Background(), standInCapacityPayload(t)), tc.createError)
			requireCapacityError(t, b.remove(), "")
		})
	}
}

func TestPipelineCapacityBlockerRefusesUnownedRows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, row, want string }{
		{"reused", capacityObject("another-uid", "active", standInToken, ""), "unexpected or missing UID"},
		{"missing-uid", capacityObject("", "active", standInToken, ""), "unexpected or missing UID"},
		{"missing-token", capacityObject("blocker-uid", "active", "", ""), "create token no longer belongs"},
		{"wrong-token", capacityObject("blocker-uid", "active", "other", ""), "create token no longer belongs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, _ := capacityStandIn(t, capacityGet(200, tc.row))
			b.uid, b.last, b.visible = "blocker-uid", "active", true
			err := b.remove()
			requireCapacityError(t, err, tc.want)
			requireCapacityError(t, err, "capacity-fixture-b (UID blocker-uid, last state active)")
			requireCapacityError(t, err, "Last error:")
		})
	}
}

func TestPipelineCapacityBlockerRetriesUncertainRequests(t *testing.T) {
	t.Parallel()
	active := capacityOwned("active", "")
	for _, tc := range []struct {
		name  string
		steps []capacityStep
	}{
		{"read-503", []capacityStep{capacityGet(503, ""), capacityGet(200, active), capacityDelete(204), capacityGet(404, "")}},
		{"partial-body", []capacityStep{capacityGet(-1, "{"), capacityGet(200, active), capacityDelete(204), capacityGet(404, "")}},
		{"malformed-json", []capacityStep{capacityGet(200, "{"), capacityGet(200, active), capacityDelete(204), capacityGet(404, "")}},
		{"unanswered-delete", []capacityStep{capacityGet(200, active), capacityDelete(0), capacityGet(200, active), capacityDelete(204), capacityGet(404, "")}},
		{"delete-404-needs-read", []capacityStep{capacityGet(200, active), capacityDelete(404), capacityGet(200, capacityOwned("deleting", "")), capacityGet(404, "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, _ := capacityStandIn(t, tc.steps...)
			b.uid, b.last, b.visible = "blocker-uid", "active", true
			requireCapacityError(t, b.remove(), "")
		})
	}
}

func TestPipelineCapacityBlockerNeedsFreshRead404(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"empty", "", "without a JSON object", 200},
		{"null", "null", "without a JSON object", 200},
		{"array", "[]", "without a JSON object", 200},
		{"deleted-is-not-404", capacityOwned("deleted", ""), "Last error: <nil>", 200},
		{"read-stuck", "", "HTTP 503", 503},
		{"retained", capacityOwned("creating", ""), "last state creating", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var steps []capacityStep
			for range 3 {
				steps = append(steps, capacityGet(tc.status, tc.body))
				if tc.name == "retained" {
					steps = append(steps, capacityDelete(409))
				}
			}
			b, _ := capacityStandIn(t, steps...)
			b.uid, b.last, b.visible = "blocker-uid", "active", true
			err := b.remove()
			requireCapacityError(t, err, "didn't reach 404")
			requireCapacityError(t, err, tc.want)
		})
	}
}

func threeCapacityReads(body string) []capacityStep {
	return []capacityStep{capacityGet(http.StatusOK, body), capacityGet(http.StatusOK, body), capacityGet(http.StatusOK, body)}
}

func requireCapacityError(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err == nil {
		return
	}
	if want == "" || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("capacity result = %v, want error containing %q", err, want)
	}
}
