package provider

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCreatePollRetriesServerErrorsUntilDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := waitConfig{Timeout: 250 * time.Millisecond, Interval: 100 * time.Millisecond}
		var reads int
		client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if strings.HasSuffix(req.URL.Path, "/runtime/events") {
				writeTestJSON(t, w, http.StatusOK, map[string]any{"events": []any{}})
				return
			}
			reads++
			writeTestError(t, w, http.StatusInternalServerError, "fixture: create poll unavailable")
		}))
		r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test", Wait: cfg})
		h := heldTestCluster(r, identityHeld)
		started := time.Now()
		err := r.waitForCreatedCluster(t.Context(), clusterWaitStart{}, h, &clusterCreateObservation{
			uid: identityHeld, sentCreate: true, admitted: true, createdHere: true,
		})
		if !errors.Is(err, errWaitTimeout) || reads != 3 || time.Since(started) != cfg.Timeout {
			t.Errorf("wait ended after %s and %d reads with %v, want a timeout after %s and three reads",
				time.Since(started), reads, err, cfg.Timeout)
		}
	})
}
