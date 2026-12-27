package acceptance

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestPipelineCapacityBlockerFinalReadHasFloor(t *testing.T) {
	t.Parallel()
	for _, latency := range []time.Duration{50 * time.Millisecond, 300 * time.Millisecond, 4 * time.Second} {
		t.Run(latency.String(), func(t *testing.T) {
			t.Parallel()
			b, clock := capacityStandIn(t, capacityGet(404, ""), capacityGet(404, ""))
			b.note(&pipelineCluster{UID: "posted-uid", State: "creating"})
			calls := 0
			wrapCapacityTransport(b, func(r *http.Request) {
				calls++
				if calls == 1 {
					clock.advance(1900 * time.Millisecond)
					return
				}
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) < 4900*time.Millisecond {
					t.Errorf("last 404 read has %s, want a five-second floor", time.Until(deadline))
				}
				clock.advance(latency)
			})
			requireCapacityError(t, b.remove(), "")
		})
	}
}

func TestPipelineCapacityBlockerDoesNotWriteAfterReadBudget(t *testing.T) {
	t.Parallel()
	b, clock := capacityStandIn(t, capacityGet(200, capacityOwned("active", "")))
	wrapCapacityTransport(b, func(*http.Request) { clock.advance(3 * time.Second) })
	mints := 0
	b.api.token = func(ctx context.Context) (string, error) {
		mints++
		return standInBearer(ctx)
	}
	requireCapacityError(t, b.remove(), "deadline expired before minting")
	if mints != 1 {
		t.Fatalf("mints = %d, want only the read mint", mints)
	}
}

func TestPipelineCapacityWriteExpiresWhileMinting(t *testing.T) {
	t.Parallel()
	b, clock := capacityStandIn(t, capacityGet(200, capacityOwned("active", "")))
	mints := 0
	b.api.token = func(ctx context.Context) (string, error) {
		mints++
		if mints == 2 {
			clock.advance(b.window)
		}
		return standInBearer(ctx)
	}
	requireCapacityError(t, b.remove(), "deadline expired after minting")
	if mints != 2 {
		t.Fatalf("mints = %d, want one read and one expired write mint", mints)
	}
}

func TestPipelineCapacityAPIUsesRemainingBudget(t *testing.T) {
	t.Parallel()
	b, clock := capacityStandIn(t, capacityGet(404, ""))
	b.api.token = func(ctx context.Context) (string, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 5*time.Second {
			t.Errorf("mint deadline = %s, want nearly 6s", time.Until(deadline))
		}
		clock.advance(5500 * time.Millisecond)
		return standInBearer(ctx)
	}
	wrapCapacityTransport(b, func(r *http.Request) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > 500*time.Millisecond || time.Until(deadline) <= 0 {
			t.Errorf("HTTP deadline = %s, want at most 500ms", time.Until(deadline))
		}
	})
	_, err := b.api.request(context.Background(), clock.now.Add(6*time.Second), http.MethodGet, b.path, nil, 404)
	requireCapacityError(t, err, "")
}

func TestPipelineCapacityAPIRejectsLateDispatch(t *testing.T) {
	t.Parallel()
	b, clock := capacityStandIn(t)
	b.api.token = func(context.Context) (string, error) {
		t.Error("expired dispatch requested a mint")
		return "", errors.New("unexpected mint")
	}
	deadline := clock.now.Add(2 * time.Second)
	clock.advance(2100 * time.Millisecond)
	_, err := b.api.request(context.Background(), deadline, http.MethodDelete, b.path, nil, 204)
	requireCapacityError(t, err, "deadline expired before minting")
}

func TestPipelineCapacityBlockerRetriesTransportFailures(t *testing.T) {
	t.Parallel()
	for name, failure := range map[string]error{
		"timeout": context.DeadlineExceeded,
		"socket":  errors.New("socket closed"),
		"status":  errors.New("malformed HTTP status line"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, _ := capacityStandIn(t, capacityGet(200, capacityOwned("active", "")), capacityDelete(204), capacityGet(404, ""))
			base := b.api.client.Transport
			first := true
			b.api.client.Transport = capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
				if first {
					first = false
					return nil, failure
				}
				return base.RoundTrip(r)
			})
			requireCapacityError(t, b.remove(), "")
		})
	}
}

type capacityRoundTrip func(*http.Request) (*http.Response, error)

func (f capacityRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func wrapCapacityTransport(b *capacityBlocker, before func(*http.Request)) {
	base := b.api.client.Transport
	b.api.client.Transport = capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		before(r)
		return base.RoundTrip(r)
	})
}
