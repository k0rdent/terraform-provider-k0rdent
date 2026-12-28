package acceptance

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPipelineRecorderHoldsCreateUID(t *testing.T) {
	t.Parallel()
	for _, encoding := range []string{"plain", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			body := []byte(`{"uid":"uid-a"}`)
			var compressed bytes.Buffer
			if encoding == "gzip" {
				writer := gzip.NewWriter(&compressed)
				_, err := writer.Write(body)
				if err = errors.Join(err, writer.Close()); err != nil {
					t.Fatal(err)
				}
				body = compressed.Bytes()
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if encoding == "gzip" {
					w.Header().Set("Content-Encoding", encoding)
				}
				w.WriteHeader(http.StatusCreated)
				if _, err := w.Write(body); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(upstream.Close)
			r := newPipelineRecorder(t, upstream.URL+"/gateway")
			gate := r.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), harnessCallLimit)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint+clusterCollection, nil)
			if err != nil {
				t.Fatal(err)
			}
			// An explicit header keeps Go from decoding gzip in transit.
			req.Header.Set("Accept-Encoding", "gzip")
			done := make(chan error, 1)
			go func() {
				done <- checkPipelineCreateResponse(upstream.Client(), req, body)
			}()
			select {
			case <-gate.accepted:
				if gate.uid != "uid-a" {
					t.Errorf("held create UID = %q, want uid-a", gate.uid)
				}
			case err := <-done:
				t.Fatalf("the create answered before the gate accepted it: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkPipelineCreateResponse(client *http.Client, req *http.Request, want []byte) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(resp.Body)
	if err = errors.Join(err, resp.Body.Close()); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated || !bytes.Equal(body, want) {
		return fmt.Errorf("released create answered %d with body %q, want 201 with %q", resp.StatusCode, body, want)
	}
	return nil
}

func TestPipelineRecorderRecordsIncomingRequests(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPatch {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		if req.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	r := newPipelineRecorder(t, upstream.URL+"/gateway")
	client := upstream.Client()

	req, err := http.NewRequest(http.MethodPatch, r.endpoint+clusterCollection+"/dropped", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("dropped upstream PATCH status = %d, want 502", resp.StatusCode)
	}
	if writes := r.writesSince(0); len(writes) != 1 || writes[0].method != http.MethodPatch || writes[0].responseError == "" {
		t.Errorf("dropped PATCH records = %+v, want one with its transport error", writes)
	}

	otherScope := "/v1/regions/us-texas-1/projects/another-project/compute/clusters/fixture"
	req, err = http.NewRequest(http.MethodDelete, r.endpoint+otherScope, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if writes := r.writesSince(0); len(writes) != 2 || writes[1].path != otherScope {
		t.Errorf("cross-scope writes = %+v, want the DELETE counted", writes)
	}

	gate := r.holdAcceptedWrite(t, http.MethodPost, clusterCollection)
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, r.endpoint+clusterCollection, nil)
		if err != nil {
			done <- err
			return
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-gate.accepted:
		close(gate.release)
	case <-time.After(time.Second):
		t.Fatal("a base-path 201 didn't match the incoming-path response gate")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := r.createCount(); got != 1 {
		t.Errorf("base-path create count = %d, want 1", got)
	}
}

func TestPipelineRecorderKeepsResponseEditFailures(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(upstream.Close)
	r := newPipelineRecorder(t, upstream.URL)
	r.setResponseEdit(func(*http.Response) error { return errors.New("fixture edit failed") })
	resp, err := upstream.Client().Post(r.endpoint+clusterCollection, "application/json", nil)
	if err == nil {
		_ = resp.Body.Close()
	}
	rows := r.snapshot()
	if len(rows) != 1 || rows[0].path != clusterCollection || rows[0].status != http.StatusCreated {
		t.Fatalf("response edit failure rows = %+v, want the incoming create and upstream status", rows)
	}
	if got := r.createCount(); got != 1 {
		t.Errorf("create count after response edit failure = %d, want 1", got)
	}
}

func TestPipelineRecorderInterceptsOnlyTheFirstMatchingWrite(t *testing.T) {
	t.Parallel()
	path := clusterCollection + "/fixture"
	for _, tc := range []struct {
		name, method string
		status       int
	}{
		{"delete-504", http.MethodDelete, http.StatusGatewayTimeout},
		{"delete-drop", http.MethodDelete, 0},
		{"patch-503", http.MethodPatch, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var forwarded atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				forwarded.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(upstream.Close)
			fixture := pipelineRequest{method: tc.method, path: path, status: tc.status, fixture: true}
			r := newPipelineRecorder(t, upstream.URL)
			defer r.interceptWrite(t, fixture.method, path, fixture.status)()
			client := upstream.Client()
			send := func(method, path string, status int) {
				t.Helper()
				req, err := http.NewRequest(method, r.endpoint+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if status == 0 && errors.Is(err, io.EOF) {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != status {
					t.Fatalf("%s %s answered %d, want %d", method, path, resp.StatusCode, status)
				}
			}
			send(http.MethodGet, path, http.StatusNoContent)
			send(fixture.method, path+"-other", http.StatusNoContent)
			send(fixture.method, path, fixture.status)
			send(fixture.method, path, http.StatusNoContent)

			want := []pipelineRequest{
				{method: fixture.method, path: path + "-other", status: http.StatusNoContent},
				fixture,
				{method: fixture.method, path: path, status: http.StatusNoContent},
			}
			if n := forwarded.Load(); n != 3 {
				t.Fatalf("upstream saw %d requests, want only the three without a fixture answer", n)
			}
			if got := r.writesSince(0); !slices.Equal(got, want) {
				t.Fatalf("recorded writes = %v, want %v", got, want)
			}
		})
	}
}
