package behavior_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestWaitHonorsCancellationDuringItsFinalObservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
	got, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
		cancel()
		return "last observation", "active", nil
	})
	if got != "last observation" || !errors.Is(err, context.Canceled) ||
		!strings.Contains(err.Error(), "resource-id") || !strings.Contains(err.Error(), "active") {
		t.Fatalf("wait returned %q, %v", got, err)
	}
}

func TestWaitStopsOnAnAuthenticationTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
		mintErr := errors.Join(k0rdent.ErrTokenMint, k0rdent.ErrAttemptTimeout)
		var polls int
		value, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
			polls++
			if polls == 1 {
				return "last observation", "creating", nil
			}
			return "", "", mintErr
		})

		if polls != 2 || value != "last observation" || !errors.Is(err, mintErr) ||
			errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), `last state "creating"`) {
			t.Fatalf("after %d polls got %q, %v, want the last observation and the mint failure", polls, value, err)
		}
	})
}

func TestWaitPollsAgainAfterAReadAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
		var polls int
		value, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
			polls++
			if polls == 1 {
				return "", "", k0rdent.ErrAttemptTimeout
			}
			return "final observation", "active", nil
		})

		if err != nil || polls != 2 || value != "final observation" {
			t.Fatalf("after %d polls got %q, %v, want the final active observation", polls, value, err)
		}
	})
}

func TestWaitPollsThroughTransientReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"bad gateway", k0rdent.NewAPIError(&http.Response{StatusCode: http.StatusBadGateway}, nil)},
		{"unavailable", k0rdent.NewAPIError(&http.Response{StatusCode: http.StatusServiceUnavailable}, nil)},
		{"gateway timeout", k0rdent.NewAPIError(&http.Response{StatusCode: http.StatusGatewayTimeout}, nil)},
		{"connection refused", readDialError("connect", syscall.ECONNREFUSED)},
		{"connection reset", readDialError("read", syscall.ECONNRESET)},
		{"unexpected EOF", k0rdent.NewRequestError("getResource", io.ErrUnexpectedEOF)},
		{"TLS handshake EOF", k0rdent.NewRequestError("getResource", &url.Error{Op: "Get", Err: io.EOF})},
		{"network timeout", readDialError("read", os.ErrDeadlineExceeded)},
		{"DNS temporary failure", readLookupError(&net.DNSError{Err: "temporary failure", IsTemporary: true})},
		{"DNS server misbehaving", readLookupError(&net.DNSError{Err: "server misbehaving"})},
		{"DNS name not found", readLookupError(&net.DNSError{Err: "no such host", IsNotFound: true})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
				var polls int
				value, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
					polls++
					if polls == 1 {
						return "", "", tc.err
					}
					return "final observation", "active", nil
				})
				if err != nil || polls != 2 || value != "final observation" {
					t.Fatalf("after %d polls got %q, %v, want the final active observation", polls, value, err)
				}
			})
		})
	}
}

func readDialError(syscallName string, err error) error {
	return k0rdent.NewRequestError("getResource", &url.Error{
		Op: "Get", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError(syscallName, err)},
	})
}

func readLookupError(err *net.DNSError) error {
	return k0rdent.NewRequestError("getResource", &url.Error{
		Op: "Get", Err: &net.OpError{Op: "dial", Net: "tcp", Err: err},
	})
}

func TestWaitReportsDNSFailureAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		lookup := &net.DNSError{Err: "no such host", Name: "api.example", IsNotFound: true}
		var polls int
		_, err := behavior.Wait(ctx, "resource-id", behavior.WaitOptions{Interval: time.Second}, func(context.Context) (string, string, error) {
			polls++
			return "", "", readLookupError(lookup)
		})
		if polls != 2 || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, lookup) {
			t.Fatalf("after %d polls got %v, want deadline and the DNS failure", polls, err)
		}
	})
}

func TestWaitClearsStaleReadFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
		connection := &url.Error{Op: "Get", Err: io.ErrUnexpectedEOF}
		var polls int
		value, err := behavior.Wait(ctx, "resource-id", opts, func(ctx context.Context) (string, string, error) {
			polls++
			switch polls {
			case 1:
				return "", "", connection
			case 2, 3:
				return "last observation", "creating", nil
			default:
				<-ctx.Done()
				return "", "", ctx.Err()
			}
		})
		if polls != 4 || value != "last observation" || !errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, connection) || strings.Contains(err.Error(), "unexpected EOF") ||
			!strings.Contains(err.Error(), `last state "creating"`) {
			t.Fatalf("after %d polls got %q, %v, want deadline with the successful observation", polls, value, err)
		}
	})
}

func TestWaitHonorsThrottleDelay(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		status       int
		delay        time.Duration
		httpDate     bool
	}{
		{name: "no header", status: http.StatusTooManyRequests, delay: time.Second},
		{name: "seconds", status: http.StatusTooManyRequests, header: "3", delay: 3 * time.Second},
		{name: "HTTP date", status: http.StatusTooManyRequests, delay: 3 * time.Second, httpDate: true},
		{name: "interval exceeds Retry-After", status: http.StatusTooManyRequests, header: "0", delay: time.Second},
		{name: "service unavailable without header", status: http.StatusServiceUnavailable, delay: time.Second},
		{name: "service unavailable seconds", status: http.StatusServiceUnavailable, header: "3", delay: 3 * time.Second},
		{name: "service unavailable HTTP date", status: http.StatusServiceUnavailable, delay: 3 * time.Second, httpDate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				header := tc.header
				if tc.httpDate {
					header = start.Add(tc.delay).UTC().Format(http.TimeFormat)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				opts := behavior.WaitOptions{Interval: time.Second, Success: []string{"active"}}
				reply := &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Retry-After": {header}},
				}
				var polls int
				_, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
					polls++
					if polls == 1 {
						return "", "", k0rdent.NewAPIError(reply, nil)
					}
					return "observed", "active", nil
				})
				if err != nil || polls != 2 || time.Since(start) != tc.delay {
					t.Fatalf("after %d polls and %s got %v, want success after %s", polls, time.Since(start), err, tc.delay)
				}
			})
		})
	}
}

func TestWaitThrottleStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		opts := behavior.WaitOptions{Interval: time.Second}
		reply := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}}
		throttled := k0rdent.NewAPIError(reply, nil)
		var polls int
		_, err := behavior.Wait(ctx, "resource-id", opts, func(context.Context) (string, string, error) {
			polls++
			return "", "", throttled
		})
		if polls != 1 || time.Since(start) != 3*time.Second || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, throttled) {
			t.Fatalf("after %d polls and %s got %v, want deadline and the HTTP 429", polls, time.Since(start), err)
		}
	})
}
