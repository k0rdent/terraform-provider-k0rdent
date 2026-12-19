package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// eventDeadlineWire answers the runtime event lookup with no events and
// records how long the lookup's context had left when it was sent.
type eventDeadlineWire struct {
	k0rdent.ClientInterface
	remaining time.Duration
	bounded   bool
}

func (w *eventDeadlineWire) ListClusterRuntimeEvents(ctx context.Context, _ k0rdent.RegionPathParam, _ k0rdent.ProjectPathParam, _ string, _ *k0rdent.ListClusterRuntimeEventsParams, _ ...k0rdent.RequestEditorFn) (*http.Response, error) {
	deadline, ok := ctx.Deadline()
	w.remaining, w.bounded = time.Until(deadline), ok
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"events":[]}`))}, nil
}

// A failed create's runtime event lookup gets at most a minute, as it did
// before it moved inside `timeouts.create`. A create budget of three hours
// still gives the lookup a minute, and a budget shorter than a minute gives
// it that budget's earlier deadline.
func TestAFailedCreatesEventLookupIsCappedAtAMinute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		budget   time.Duration
		min, max time.Duration
	}{
		{name: "three hour budget", budget: 3 * time.Hour, min: 50 * time.Second, max: time.Minute},
		{name: "ten second budget", budget: 10 * time.Second, min: time.Second, max: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := &eventDeadlineWire{}
			r := withMeta(&clusterResource{}, &Meta{Client: &k0rdent.ClientWithResponses{ClientInterface: wire}})
			budget, cancel := context.WithTimeout(t.Context(), tc.budget)
			defer cancel()
			if err := r.explainFailureWithin(budget, clusterTarget{region: "test", project: "test"}, "c1", errors.New("failed")); err == nil {
				t.Fatal("the failure was lost")
			}
			if !wire.bounded || wire.remaining < tc.min || wire.remaining > tc.max {
				t.Errorf("the event lookup had %s left (deadline set = %t), want between %s and %s", wire.remaining, wire.bounded, tc.min, tc.max)
			}
		})
	}
}
