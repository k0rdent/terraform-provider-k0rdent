package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoggingRecordsResponseStatus(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	tests := []struct {
		name       string
		serve      http.HandlerFunc
		wantStatus int
	}{
		{"explicit", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			if _, err := w.Write([]byte("response body must not be logged")); err != nil {
				t.Errorf("write explicit response: %v", err)
			}
		}, http.StatusCreated},
		{"implicit", func(w http.ResponseWriter, _ *http.Request) {
			if _, err := w.Write([]byte("response body must not be logged")); err != nil {
				t.Errorf("write implicit response: %v", err)
			}
		}, http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logs.Reset()
			h := logging(newRequestCounts(), test.serve)
			req := httptest.NewRequest(http.MethodGet, "/v1/regions/r/projects/p/networking/networks/n", nil)
			req.Header.Set("User-Agent", "test-agent")
			req.Header.Set("Authorization", "Bearer must-not-be-logged")
			h.ServeHTTP(httptest.NewRecorder(), req)

			got := logs.String()
			for _, want := range []string{
				`GET /v1/regions/r/projects/p/networking/networks/n ua="test-agent" auth=present seq=1`,
				"seq=1 status=" + strconv.Itoa(test.wantStatus),
			} {
				if !strings.Contains(got, want) {
					t.Errorf("log doesn't contain %q:\n%s", want, got)
				}
			}
			for _, secret := range []string{"must-not-be-logged", "response body"} {
				if strings.Contains(got, secret) {
					t.Errorf("log contains %q:\n%s", secret, got)
				}
			}
			t.Logf("fake request log:\n%s", got)
		})
	}

	t.Run("concurrent requests keep their own statuses", func(t *testing.T) {
		logs.Reset()
		started := make(chan struct{})
		finish := make(chan struct{})
		h := logging(newRequestCounts(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/created" {
				close(started)
				<-finish
				w.WriteHeader(http.StatusCreated)
				return
			}
			w.WriteHeader(http.StatusConflict)
		}))
		type response struct {
			path   string
			status int
		}
		responses := make(chan response, 2)
		serve := func(path string) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("User-Agent", "test-agent")
			req.Header.Set("Authorization", "Bearer must-not-be-logged")
			recorder := httptest.NewRecorder()
			h.ServeHTTP(recorder, req)
			responses <- response{path: path, status: recorder.Code}
		}

		go serve("/created")
		<-started
		go serve("/conflict")
		if got := <-responses; got.path != "/conflict" || got.status != http.StatusConflict {
			t.Errorf("the first answer was %+v, want the 409 for /conflict", got)
		}
		close(finish)
		if got := <-responses; got.path != "/created" || got.status != http.StatusCreated {
			t.Errorf("the second answer was %+v, want the 201 for /created", got)
		}

		requests := map[string]string{}
		statuses := map[string]int{}
		for _, line := range strings.Split(logs.String(), "\n") {
			fields := strings.Fields(line)
			switch {
			case len(fields) == 7 && fields[2] == http.MethodGet:
				requests[fields[3]] = strings.TrimPrefix(fields[6], "seq=")
			case len(fields) == 4 && strings.HasPrefix(fields[2], "seq=") && strings.HasPrefix(fields[3], "status="):
				status, err := strconv.Atoi(strings.TrimPrefix(fields[3], "status="))
				if err != nil {
					t.Errorf("can't read status line %q: %v", line, err)
					continue
				}
				statuses[strings.TrimPrefix(fields[2], "seq=")] = status
			}
		}
		if len(requests) != 2 || len(statuses) != 2 {
			t.Fatalf("read requests %v and statuses %v from log:\n%s", requests, statuses, logs.String())
		}
		for path, want := range map[string]int{"/created": http.StatusCreated, "/conflict": http.StatusConflict} {
			seq := requests[path]
			if got := statuses[seq]; got != want {
				t.Errorf("%s has seq=%s and status=%d, want %d in log:\n%s", path, seq, got, want, logs.String())
			}
		}
		t.Logf("interleaved fake request log:\n%s", logs.String())
	})
}

// The benchmark runs the fake with the round trip a real stack takes, so a
// figure measured here carries the cost of each request the provider makes.
// Without it, a provider that made ten times the requests it needs would time
// the same as one that didn't.
func TestLatencyDelaysEveryAPIRequest(t *testing.T) {
	const latency = 40 * time.Millisecond
	h := delayed(latency, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	for _, path := range []string{"/v1/regions", "/v1/regions/global/auth/token"} {
		start := time.Now()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if took := time.Since(start); took < latency {
			t.Errorf("%s answered in %s, under the %s asked for", path, took, latency)
		}
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s answered %d, and the handler behind the delay answers 204", path, rec.Code)
		}
	}
}

// The harness's own routes aren't the API, so a run with latency still starts
// and stops as quickly as one without.
func TestLatencyLeavesTheHarnessRoutesAlone(t *testing.T) {
	h := delayed(time.Second, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	start := time.Now()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/_harness/ready", nil))
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("/_harness/ready took %s, and the latency is for API routes only", took)
	}
}

// A request whose caller has gone stops waiting, so a cancelled run doesn't
// hold the fake's goroutines for the rest of the delay.
func TestLatencyStopsWhenTheCallerLeaves(t *testing.T) {
	called := false
	h := delayed(time.Hour, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	req := httptest.NewRequest(http.MethodGet, "/v1/regions", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	h.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
	if called {
		t.Error("the handler ran for a caller that had already gone")
	}
}
