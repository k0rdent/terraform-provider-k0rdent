package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// A create without an ID in its answer is never recorded. The new matches are
// named, because each of them can be another run's subscription.
func TestAWebhookCreateWithoutAnIDIsNamedAndNotRecorded(t *testing.T) {
	const older, first, second = "f9c3911d-4380-47a9-92da-763d1230552a", testSubscriptionID, "b1f5b0b9-54f1-45ac-a5bb-3e2d8a0a3f0c"
	for name, tc := range map[string]struct {
		status   int      // 0 closes the connection
		now      []string // listed after the create
		later    []string // listed from the third read after it
		failRead bool     // the third read fails
		named    []string
	}{
		"a 201 and one new":                    {status: 201, now: []string{older, first}, named: []string{first}},
		"a 201 and one new that shows up late": {status: 201, now: []string{older}, later: []string{older, first}, named: []string{first}},
		"a 201 and two new":                    {status: 201, now: []string{first, second}, named: []string{first, second}},
		"a 201 and nothing new":                {status: 201, now: []string{older}, later: []string{older}},
		"a 201 and the list fails later":       {status: 201, now: []string{older}, failRead: true},
		"a 200 and one new":                    {status: 200, now: []string{older, first}, named: []string{first}},
		"a 500 and one new":                    {status: 500, now: []string{older, first}, named: []string{first}},
		"no answer and one new":                {status: 0, now: []string{older, first}, named: []string{first}},
	} {
		t.Run(name, func(t *testing.T) {
			posts, reads := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost {
					posts++
					if tc.status == 0 {
						dropDeleteResponse(t, w)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					if _, err := w.Write([]byte("{}")); err != nil {
						t.Error(err)
					}
					return
				}
				ids := []string{older}
				if posts > 0 {
					reads++
					ids = tc.now
					if reads > 2 {
						ids = tc.later
						if tc.failRead {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
					}
				}
				rows := []any{}
				for _, id := range ids {
					rows = append(rows, map[string]any{"id": id, "url": "https://hooks.example.test/x", "event_types": []string{},
						"secret_version": 1, "is_active": true, "created_at": "2026-10-11T00:00:00Z"})
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{"subscriptions": rows}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			r := withMeta(&webhookSubscriptionResource{}, testClusterMeta(t, server.URL, time.Minute))
			resp := createSubscription(t, r)
			text := diagText(resp.Diagnostics)
			if posts != 1 {
				t.Errorf("%d creates were sent, want 1", posts)
			}
			if !resp.State.Raw.IsNull() && stateID(t, resp.State) != "" {
				t.Errorf("state holds %q", stateID(t, resp.State))
			}
			if !resp.Diagnostics.HasError() || !strings.Contains(text, "take it over with `adopt_uid`") {
				t.Errorf("the lost create isn't reported:\n%s", text)
			}
			for _, id := range []string{older, first, second} {
				if got, want := strings.Contains(text, adoptLine(id)), slices.Contains(tc.named, id); got != want {
					t.Errorf("the line for %s is there: %t, want %t:\n%s", id, got, want, text)
				}
			}
		})
	}
}
