package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// sendCreate sends a network create marked to wait for its answer, or with
// mint a token request under the same context.
func sendCreate(ctx context.Context, t *testing.T, url string, rt createAnswerTransport, mint bool) (string, error) {
	t.Helper()
	client, err := k0rdent.NewClient(url, k0rdent.WithHTTPClient(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatal(err)
	}
	ctx = awaitsCreateAnswer(ctx, "createNetwork")
	var resp *http.Response
	if mint {
		resp, err = client.MintToken(ctx, k0rdent.MintTokenJSONRequestBody{})
	} else {
		resp, err = client.CreateNetworkWithBody(ctx, "test", "test", "application/json", strings.NewReader(`{}`))
	}
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(resp.Body)
	return string(body), errors.Join(err, resp.Body.Close())
}

// heldServer reports each request it receives and answers once release closes.
func heldServer(t *testing.T) (url string, received <-chan struct{}, release chan struct{}, count *atomic.Int32) {
	t.Helper()
	got, release := make(chan struct{}, 4), make(chan struct{})
	count = new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("read the create: %v", err)
		}
		count.Add(1)
		got <- struct{}{}
		select {
		case <-release:
			w.WriteHeader(http.StatusCreated)
			if _, err := io.WriteString(w, `{"uid":"made"}`); err != nil {
				t.Errorf("answer: %v", err)
			}
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, got, release, count
}

func TestCreateAnswerOutlivesAnInterrupt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mint    bool
		grace   time.Duration
		answers bool
		timeout time.Duration
		want    error
	}{
		"answer in time":               {grace: time.Minute, answers: true},
		"no answer in time":            {grace: 20 * time.Millisecond, want: context.Canceled},
		"token request":                {mint: true, grace: time.Minute, want: context.Canceled},
		"deadline while waiting":       {grace: time.Minute, timeout: 200 * time.Millisecond, want: context.DeadlineExceeded},
		"deadline is not an interrupt": {grace: time.Minute, timeout: -1, want: context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			url, received, release, count := heldServer(t)
			var ended atomic.Bool
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			interrupts := tc.timeout >= 0
			if tc.timeout != 0 {
				limit := tc.timeout
				if !interrupts {
					limit = 200 * time.Millisecond
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, limit)
				defer cancel()
			}
			go func() {
				<-received
				if interrupts {
					interrupt()
				}
				if tc.answers {
					// A dropped request ends the call in this time.
					testwait.Within(t.Context(), 50*time.Millisecond, 5*time.Millisecond, func(context.Context) bool { return ended.Load() })
					close(release)
				}
			}()
			started := time.Now()
			body, err := sendCreate(ctx, t, url, createAnswerTransport{base: NewPlatformTransport(), grace: tc.grace}, tc.mint)
			ended.Store(true)
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && body != `{"uid":"made"}` {
				t.Errorf("body = %q", body)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Errorf("took %s", took)
			}
			if n := count.Load(); n != 1 {
				t.Errorf("the server received %d requests, want 1", n)
			}
		})
	}
}

// An interrupt before the request is written stops it, so no create reaches
// the platform after the interrupt.
func TestCreateAnswerNeverSendsAfterAnInterrupt(t *testing.T) {
	t.Parallel()
	url, _, release, count := heldServer(t)
	close(release)

	t.Run("already interrupted", func(t *testing.T) {
		ctx, interrupt := context.WithCancel(t.Context())
		interrupt()
		_, err := sendCreate(ctx, t, url, createAnswerTransport{base: NewPlatformTransport(), grace: time.Minute}, false)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})
	t.Run("while connecting", func(t *testing.T) {
		ctx, interrupt := context.WithCancel(t.Context())
		base := NewPlatformTransport()
		dial := base.DialContext
		base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			interrupt()
			<-ctx.Done()
			// The connection still completes, as a slow one might.
			return dial(context.WithoutCancel(ctx), network, address)
		}
		_, err := sendCreate(ctx, t, url, createAnswerTransport{base: base, grace: time.Minute}, false)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})
	if n := count.Load(); n != 0 {
		t.Errorf("%d creates were sent after an interrupt, want 0", n)
	}
}

// roundTrip is a RoundTripper made of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// The interrupt can come at the moment of the send. Either the body isn't sent,
// or the interrupt waits for the answer.
func TestCreateAnswerAtTheMomentOfTheSend(t *testing.T) {
	t.Parallel()
	for name, sendsFirst := range map[string]bool{"interrupt first": false, "send first": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			sent := ""
			base := roundTrip(func(req *http.Request) (*http.Response, error) {
				part := make([]byte, 1)
				if sendsFirst {
					if _, err := io.ReadFull(req.Body, part); err != nil {
						return nil, err
					}
					sent = string(part)
				}
				interrupt()
				select {
				case <-req.Context().Done():
				case <-time.After(50 * time.Millisecond):
				}
				rest, err := io.ReadAll(req.Body)
				if sent += string(rest); err != nil {
					return nil, err
				}
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("made"))}, nil
			})
			body, err := sendCreate(ctx, t, "http://127.0.0.1", createAnswerTransport{base: base, grace: time.Minute}, false)
			if sendsFirst && (err != nil || body != "made" || sent != "{}") {
				t.Errorf("sent %q and got %q and error %v, want the whole body and its answer", sent, body, err)
			}
			if !sendsFirst && (!errors.Is(err, context.Canceled) || sent != "") {
				t.Errorf("sent %q and got error %v, want nothing sent and context.Canceled", sent, err)
			}
		})
	}
}
