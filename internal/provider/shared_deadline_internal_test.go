package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// An operation that gives up on a token request because its own time is short
// speaks only for itself. One waiting on that request asks again, no sooner
// than the platform said.
func TestOneOperationsDeadlineDoesNotFailTheOthersToken(t *testing.T) {
	slow := func(answer mintAnswer) mintAnswer {
		return func(req *http.Request) (*http.Response, error) {
			<-time.After(900 * time.Millisecond)
			return answer(req)
		}
	}
	for name, tc := range map[string]struct {
		first mintAnswer
		wait  time.Duration
	}{
		"429 with Retry-After":    {first: mintRefusal(429, "2"), wait: 2 * time.Second},
		"503 with Retry-After":    {first: mintRefusal(503, "2"), wait: 2 * time.Second},
		"429 without Retry-After": {first: mintRefusal(429, "")},
		"503 without Retry-After": {first: mintRefusal(503, "")},
		"dropped connection":      {first: mintError(io.EOF)},
		"truncated body":          {first: mintTruncated},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				script := &mintScript{answers: []mintAnswer{slow(tc.first), mintGood(900)}}
				rt := newRateLimitTransport(script)
				rt.jitter = func(d time.Duration) time.Duration { return d }
				client, err := k0rdent.New("https://example.invalid", k0rdent.WithTransport(rt),
					k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("sa", testMintSecret, nil)))
				if err != nil {
					t.Fatal(err)
				}
				read := func(left time.Duration) <-chan error {
					done := make(chan error, 1)
					go func() {
						ctx, cancel := context.WithTimeout(t.Context(), left)
						defer cancel()
						done <- readWithToken(ctx, client)
					}()
					synctest.Wait()
					return done
				}
				start := time.Now()
				short := read(time.Second)
				long, longer := read(time.Minute), read(time.Hour)
				if err := <-short; err == nil {
					t.Error("the operation with a second left got a token")
				}
				if took := time.Since(start); took > time.Second {
					t.Errorf("the operation with a second left took %s", took)
				}
				for _, done := range []<-chan error{long, longer} {
					if err := <-done; err != nil {
						t.Errorf("an operation with time left failed: %v", err)
					}
				}
				if len(script.at) != 2 {
					t.Fatalf("%d token requests, want 2", len(script.at))
				}
				if got := script.at[1].Sub(script.at[0]); got < tc.wait+900*time.Millisecond {
					t.Errorf("asked again %s after the first request, sooner than the platform's %s", got, tc.wait)
				}
			})
		})
	}
}

// Subscriptions share one list the same way, so a lookup that is cancelled or
// runs out of time doesn't fail the ones that joined it.
func TestOneLookupsDeadlineDoesNotFailTheSharedWebhookList(t *testing.T) {
	const good = `{"subscriptions":[]}`
	hang := func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	throttled := func(req *http.Request) (*http.Response, error) {
		<-time.After(500 * time.Millisecond)
		return mintRefusal(429, "5")(req)
	}
	for name, tc := range map[string]struct {
		first  mintAnswer
		cancel bool
	}{
		"deadline passes": {first: hang}, "cancelled": {first: hang, cancel: true}, "wait past the deadline": {first: throttled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lists := 0
				client, err := k0rdent.New("https://example.invalid", k0rdent.WithTransport(newRateLimitTransport(
					retryTransportFunc(func(req *http.Request) (*http.Response, error) {
						if lists++; lists == 1 {
							return tc.first(req)
						}
						return mintReply(http.StatusOK, "", good)(req)
					}))))
				if err != nil {
					t.Fatal(err)
				}
				meta := &Meta{Client: client, Wait: waitConfig{Timeout: time.Hour}}
				lookup := func(ctx context.Context) <-chan error {
					done := make(chan error, 1)
					go func() {
						_, _, diags := findWebhookSubscription(ctx, meta, listedSubscriptionID(0))
						if diags.HasError() {
							done <- fmt.Errorf("%s: %s", diags[0].Summary(), diags[0].Detail())
							return
						}
						done <- nil
					}()
					synctest.Wait()
					return done
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				first := lookup(ctx)
				joined := []<-chan error{lookup(t.Context()), lookup(t.Context())}
				if tc.cancel {
					cancel()
				}
				if err := <-first; err == nil {
					t.Error("the first lookup succeeded")
				}
				for _, done := range joined {
					if err := <-done; err != nil {
						t.Errorf("a lookup with time left failed: %v", err)
					}
				}
				if lists != 2 {
					t.Errorf("%d lists sent, want 2", lists)
				}
			})
		})
	}
}

// The refusal an operation gets without sending names the time that is left of
// the platform's wait, and its own deadline.
func TestATokenRequestHeldBackNamesItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &mintScript{answers: []mintAnswer{mintRefusal(429, "45"), mintGood(900)}}
		client := script.client(t)
		var errs []string
		for _, left := range []time.Duration{10 * time.Second, 20 * time.Second} {
			ctx, cancel := context.WithTimeout(t.Context(), left)
			err := readWithToken(ctx, client)
			cancel()
			if err == nil {
				t.Fatalf("an operation with %s left got a token before the platform's wait ended", left)
			}
			errs = append(errs, err.Error())
			<-time.After(5 * time.Second)
		}
		want := []string{"asked for a wait of 45s, longer than the 10s left", "asked for a wait of 40s, longer than the 20s left"}
		if !slices.EqualFunc(errs, want, strings.Contains) || len(script.at) != 1 {
			t.Errorf("%d token requests and errors %q, want 1 and %q", len(script.at), errs, want)
		}
		if err := readWithToken(t.Context(), client); err != nil || len(script.at) != 2 || script.at[1].Sub(script.at[0]) < 45*time.Second {
			t.Errorf("after the wait: error %v, requests at %v, want one more, 45s after the first", err, script.at)
		}
	})
}
