package behavior_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestZeroRetryPolicyUsesTheCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		response, err := behavior.Send(ctx, behavior.RetryPolicy{}, http.MethodGet, "read", func(attempt context.Context) (*http.Response, error) {
			if got, ok := attempt.Deadline(); !ok || !got.Equal(deadline) || attempt.Err() != nil {
				t.Fatalf("attempt deadline = %v, error = %v, want caller deadline %v", got, attempt.Err(), deadline)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		if err != nil || response.HTTP == nil || response.HTTP.StatusCode != http.StatusOK {
			t.Fatalf("response = %+v, error = %v", response, err)
		}
	})
}

func TestDirectExchangeDoesNotRetryWithANegativeBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		_, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{Retries: -1}, http.MethodGet, "read",
			func(context.Context) (*http.Response, error) {
				attempts++
				if attempts > 1 {
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			})
		var apiErr *k0rdent.APIError
		if attempts != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("read made %d attempts and returned %v, want one attempt and the 503 error", attempts, err)
		}
	})
}

func TestExchangeDoesNotRetryAPostLabeledAsARead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		_, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second}, http.MethodGet, "create",
			func(context.Context) (*http.Response, error) {
				attempts++
				if attempts > 1 {
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}
				request, requestErr := http.NewRequest(http.MethodPost, "https://example.test/create", nil)
				if requestErr != nil {
					t.Fatal(requestErr)
				}
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Request:    request,
					Body:       http.NoBody,
				}, nil
			})
		var apiErr *k0rdent.APIError
		if attempts != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("POST labeled GET made %d attempts and returned %v, want one attempt and the 503 error", attempts, err)
		}
	})
}

func TestExchangeRetriesAReadOnlyAfterATransientStatus(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusTooManyRequests: 2, http.StatusBadGateway: 2, http.StatusServiceUnavailable: 2, http.StatusGatewayTimeout: 2,
		http.StatusInternalServerError: 1, http.StatusNotImplemented: 1, http.StatusNotFound: 1, http.StatusConflict: 1, http.StatusRequestTimeout: 1,
	} {
		synctest.Test(t, func(t *testing.T) {
			attempts := 0
			_, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second}, http.MethodGet, "read",
				func(context.Context) (*http.Response, error) {
					attempts++
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				})
			var apiErr *k0rdent.APIError
			if attempts != want || !errors.As(err, &apiErr) || apiErr.StatusCode != status {
				t.Errorf("a read answered %d was sent %d times and returned %v, want %d times and that status", status, attempts, err, want)
			}
		})
	}
}

func TestExchangeNeverRetriesCredentialDownload(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				_, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second},
					http.MethodGet, "getClusterKubeconfig", func(context.Context) (*http.Response, error) {
						attempts++
						request, requestErr := http.NewRequest(method, "https://example.test/kubeconfig", nil)
						if requestErr != nil {
							t.Fatal(requestErr)
						}
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Request: request, Body: http.NoBody}, nil
					})
				var apiErr *k0rdent.APIError
				if attempts != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
					t.Fatalf("credential download made %d attempts and returned %v", attempts, err)
				}
			})
		})
	}
}

func TestResponseHelpersCanReadTheResultOfATransportFailure(t *testing.T) {
	cause := errors.New("connection unavailable")
	response, err := behavior.Send(t.Context(), behavior.RetryPolicy{}, http.MethodGet, "read", func(context.Context) (*http.Response, error) {
		return nil, cause
	})
	if !errors.Is(err, cause) {
		t.Fatalf("send error = %v, want %v", err, cause)
	}

	value, decodeErr := behavior.Decode[string](response, "read", http.StatusOK)
	if value != "" {
		t.Fatalf("decoded value = %q, want empty", value)
	}
	for _, err := range []error{decodeErr, behavior.ExpectStatus(response, "read", http.StatusNoContent)} {
		var apiErr *k0rdent.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 0 || apiErr.Operation != "read" {
			t.Fatalf("response helper error = %v, want a typed read error without an HTTP status", err)
		}
	}
}

func TestReceiveKeepsOnlyCompleteServiceErrorResponses(t *testing.T) {
	const missing = `{"error":{"code":404,"message":"gone"}}`
	for _, tc := range []struct {
		name     string
		body     io.Reader
		complete bool
	}{
		{name: "complete", body: strings.NewReader(missing), complete: true},
		{name: "interrupted", body: io.MultiReader(strings.NewReader(missing), iotest.ErrReader(io.ErrUnexpectedEOF))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := behavior.Receive[string](t.Context(), behavior.RetryPolicy{}, http.MethodGet, "read", http.StatusOK,
				func(context.Context) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{"X-Request-Id": {"read-request"}},
						Body:       io.NopCloser(tc.body),
					}, nil
				})
			var apiErr *k0rdent.APIError
			if result.Decoded() || result.Value != "" || !errors.As(err, &apiErr) ||
				apiErr.StatusCode != http.StatusNotFound || apiErr.RequestID != "read-request" {
				t.Fatalf("read returned %+v, %v", result, err)
			}
			if tc.complete {
				if result.Answer.HTTP == nil || string(result.Answer.Body) != missing || !errors.Is(err, k0rdent.ErrNotFound) {
					t.Fatalf("complete answer = %+v, %v", result.Answer, err)
				}
				return
			}
			if result.Answer.HTTP != nil || result.Answer.Body != nil || !errors.Is(err, io.ErrUnexpectedEOF) ||
				errors.Is(err, k0rdent.ErrNotFound) {
				t.Fatalf("interrupted answer = %+v, %v", result.Answer, err)
			}
		})
	}
}

func TestDecodeUsesJSONCharsetAndRejectsNull(t *testing.T) {
	type value struct {
		ID string `json:"id"`
	}
	header := http.Header{"Content-Type": {"application/json; charset=utf-8"}, "X-Request-Id": {"read-request"}}
	httpResponse := &http.Response{StatusCode: http.StatusOK, Header: header}
	response := behavior.Response{HTTP: httpResponse, Body: []byte(`{"id":"example","futureField":true}`)}
	got, err := behavior.Decode[value](response, "read", http.StatusOK)
	if err != nil || got.ID != "example" {
		t.Fatalf("decoded value = %+v, error = %v", got, err)
	}

	response.Body = []byte("  null")
	got, err = behavior.Decode[value](response, "read", http.StatusOK)
	var apiErr *k0rdent.APIError
	if got.ID != "" || !errors.As(err, &apiErr) || apiErr.RequestID != "read-request" || apiErr.StatusCode != http.StatusOK {
		t.Fatalf("null decoded as %+v, error = %v", got, err)
	}
}

func TestDecodeReportsSanitizedResponseFailures(t *testing.T) {
	type credential struct {
		Token     string    `json:"token"`
		ExpiresIn int64     `json:"expires_in"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	const secret = "fixture-credential-7c913"
	const oversizedNumber = "912345678901234567890"
	for _, tc := range []struct {
		name, contentType, body, want string
		kind                          k0rdent.ResponseDecodeKind
		expected                      reflect.Kind
		hasOffset                     bool
	}{
		{"media type", "text/plain", secret, "did not have a JSON content type", k0rdent.DecodeContentType, reflect.Invalid, false},
		{"null", "application/json", " null\n", "JSON was null", k0rdent.DecodeJSONNull, reflect.Invalid, false},
		{"syntax", "application/json", `{"token":"` + secret + `","expires_in":@}`, "contains invalid JSON", k0rdent.DecodeJSONSyntax, reflect.Invalid, true},
		{"type", "application/json", `{"token":"` + secret + `","expires_in":` + oversizedNumber + `}`, "expected Go kind int64", k0rdent.DecodeJSONType, reflect.Int64, true},
		{"custom decoder", "application/json", `{"expires_at":"` + secret + `"}`, "JSON could not be decoded", k0rdent.DecodeJSONValue, reflect.Invalid, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := behavior.Response{
				HTTP: &http.Response{
					StatusCode: http.StatusCreated,
					Status:     "201 Created",
					Header:     http.Header{"Content-Type": {tc.contentType}, "X-Request-Id": {"credential-request"}},
				},
				Body: []byte(tc.body),
			}
			value, err := behavior.Decode[credential](response, "createCredential", http.StatusCreated)
			failure, ok := err.(*k0rdent.APIError)
			if value != (credential{}) || !ok || failure.Operation != "createCredential" ||
				failure.StatusCode != http.StatusCreated || failure.Status != "201 Created" ||
				failure.RequestID != "credential-request" || failure.Envelope != k0rdent.EnvelopeNone || failure.Body != nil {
				t.Fatalf("unexpected value or API error metadata, error type %T", err)
			}
			cause, ok := errors.AsType[*k0rdent.ResponseDecodeError](err)
			if !ok || cause.Kind != tc.kind || cause.ExpectedKind != tc.expected || (cause.Offset > 0) != tc.hasOffset {
				t.Fatalf("unexpected decode cause, type %T", failure.Unwrap())
			}
			if failure.Message != cause.Error() || !strings.Contains(err.Error(), tc.want) ||
				err.Error() != "201 Created: "+cause.Error()+" (requestId credential-request)" ||
				failure.ErrorWithoutRequestID() != "201 Created: "+cause.Error() {
				t.Errorf("decode diagnostic lost the cause, status, or request ID")
			}
			for _, rendered := range []string{err.Error(), failure.ErrorWithoutRequestID(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), fmt.Sprintf("%#v", cause)} {
				for _, private := range []string{secret, oversizedNumber, "invalid character", "cannot unmarshal", "cannot parse", "no decodable error body"} {
					if strings.Contains(rendered, private) {
						t.Error("decode diagnostic exposed parser data or used the generic fallback")
					}
				}
			}
			if _, ok := errors.AsType[*json.SyntaxError](err); ok {
				t.Error("raw JSON syntax error was retained")
			}
			if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
				t.Error("raw JSON type error was retained")
			}
			if _, ok := errors.AsType[*time.ParseError](err); ok {
				t.Error("raw time parser error was retained")
			}
		})
	}
}

func TestDecodePreservesStatusDiagnostics(t *testing.T) {
	const body = `{"error":{"code":404,"message":"missing","requestId":"service-id"}}`
	response := behavior.Response{
		HTTP: &http.Response{
			StatusCode: http.StatusNotFound,
			Status:     "404 Not Found",
			Header:     http.Header{"Content-Type": {"text/plain"}, "X-Request-Id": {"gateway-id"}},
		},
		Body: []byte(body),
	}
	for _, expected := range []int{http.StatusOK, http.StatusNotFound} {
		_, err := behavior.Decode[string](response, "read", expected)
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if !ok || !errors.Is(err, k0rdent.ErrNotFound) || failure.Operation != "read" ||
			failure.StatusCode != http.StatusNotFound || string(failure.Body) != body ||
			failure.Unwrap() != nil || err.Error() != "404 Not Found: missing (requestId service-id)" {
			t.Fatalf("expected status %d, error = %v", expected, err)
		}
	}

	response.HTTP.StatusCode = http.StatusAccepted
	response.HTTP.Status = "202 Accepted"
	_, err := behavior.Decode[string](response, "read", http.StatusOK)
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusAccepted || failure.Body != nil || failure.Unwrap() != nil ||
		err.Error() != "202 Accepted (requestId gateway-id; no decodable error body)" {
		t.Fatalf("unexpected 2xx status error = %v", err)
	}
}

func TestCallJSONNeverReplaysAnUnansweredPOST(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input := map[string]string{"id": "example"}
		var attempts int
		value, err := behavior.CallJSON[string](t.Context(), behavior.DefaultRetryPolicy(), http.MethodPost, "create", input,
			func(_ context.Context, body io.Reader) (*http.Response, error) {
				attempts++
				sent, err := io.ReadAll(body)
				if err != nil || string(sent) != `{"id":"example"}` {
					t.Fatalf("sent body = %q, error = %v", sent, err)
				}
				return nil, &url.Error{Op: "Post", URL: "https://example.test", Err: io.ErrUnexpectedEOF}
			}, http.StatusCreated)
		var apiErr *k0rdent.APIError
		if attempts != 1 || value != "" || !errors.Is(err, io.ErrUnexpectedEOF) ||
			!errors.As(err, &apiErr) || apiErr.Operation != "create" {
			t.Fatalf("create returned %q, %v after %d attempts", value, err, attempts)
		}
	})
}

func TestInterruptedErrorBodyCannotConfirmAResourceIsMissing(t *testing.T) {
	for _, test := range []struct {
		name       string
		priorError bool
		wantStatus int
		wantID     string
	}{
		{name: "keep interrupted response metadata", wantStatus: http.StatusNotFound, wantID: "interrupted"},
		{name: "keep last complete API error", priorError: true, wantStatus: http.StatusServiceUnavailable, wantID: "service"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts int
				policy := behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second}
				_, err := behavior.Send(t.Context(), policy, http.MethodGet, "read", func(context.Context) (*http.Response, error) {
					attempts++
					if test.priorError && attempts == 1 {
						return &http.Response{
							StatusCode: http.StatusServiceUnavailable,
							Header:     http.Header{"X-Request-Id": {"service"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"message":"busy"}}`)),
						}, nil
					}
					body := io.MultiReader(strings.NewReader(`{"error":{"code":404,"message":"gone"}}`), iotest.ErrReader(io.ErrUnexpectedEOF))
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{"X-Request-Id": {"interrupted"}},
						Body:       io.NopCloser(body),
					}, nil
				})
				var apiErr *k0rdent.APIError
				if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, k0rdent.ErrNotFound) ||
					!errors.As(err, &apiErr) || apiErr.StatusCode != test.wantStatus || apiErr.RequestID != test.wantID {
					t.Fatalf("read returned %v after %d attempt(s), want status %d, request %q and the read failure",
						err, attempts, test.wantStatus, test.wantID)
				}
			})
		})
	}
}

func TestTimeoutReadingAnErrorBodyKeepsTheHTTPStatus(t *testing.T) {
	for _, test := range []struct {
		name           string
		callerDeadline time.Duration
		attemptTimeout time.Duration
		want           error
		notWant        error
	}{
		{"attempt", 2 * time.Second, time.Second, k0rdent.ErrAttemptTimeout, context.DeadlineExceeded},
		{"caller", time.Second, 2 * time.Second, context.DeadlineExceeded, k0rdent.ErrAttemptTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), test.callerDeadline)
				defer cancel()
				policy := behavior.RetryPolicy{AttemptTimeout: test.attemptTimeout}
				_, err := behavior.Send(ctx, policy, http.MethodGet, "read", func(attempt context.Context) (*http.Response, error) {
					reader, writer := io.Pipe()
					go func() {
						<-attempt.Done()
						_ = writer.CloseWithError(attempt.Err())
					}()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"X-Request-Id": {"stalled"}},
						Body:       reader,
					}, nil
				})
				var apiErr *k0rdent.APIError
				if !errors.Is(err, test.want) || errors.Is(err, test.notWant) ||
					!errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.RequestID != "stalled" {
					t.Fatalf("read returned %v, want %v with status 503 and request ID", err, test.want)
				}
			})
		})
	}
}

func TestParseRetryAfterKeepsLargeDelaysAndRejectsMalformedValues(t *testing.T) {
	for _, test := range []struct {
		header string
		want   time.Duration
		ok     bool
	}{
		{header: "+5", want: 5 * time.Second, ok: true},
		{header: "2147483648", want: 2147483648 * time.Second, ok: true},
		{header: "9223372036", want: 9223372036 * time.Second, ok: true},
		{header: "9223372037", want: math.MaxInt64, ok: true},
		{header: "10000000000000000000000", want: math.MaxInt64, ok: true},
		{header: "10000000000000000000000 seconds"},
	} {
		got, ok := behavior.ParseRetryAfter(test.header, time.Time{})
		if got != test.want || ok != test.ok {
			t.Errorf("Retry-After %q: got (%v, %t), want (%v, %t)", test.header, got, ok, test.want, test.ok)
		}
	}
}

func TestRetryAfterRespectsCallerDeadlineAndPolicyCap(t *testing.T) {
	for _, test := range []struct {
		name     string
		header   string
		cap      time.Duration
		deadline time.Duration
		wantWait time.Duration
	}{
		{name: "whitespace and exact cap", header: " 1 ", cap: time.Second, deadline: 2 * time.Second, wantWait: time.Second},
		{name: "greater than cap", header: "1", cap: 999 * time.Millisecond, deadline: 2 * time.Second},
		{name: "equal to deadline", header: "1", cap: 2 * time.Second, deadline: time.Second},
		{name: "overflows duration", header: "10000000000000000000000", cap: time.Minute, deadline: 2 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkRetryAfter(t, test.header, test.cap, test.deadline, test.wantWait)
		})
	}
}

func checkRetryAfter(t *testing.T, header string, maxDelay, deadline, wantWait time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), deadline)
		defer cancel()
		policy := behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second, MaxRetryAfter: maxDelay}
		attempts := 0
		start := time.Now()
		_, err := behavior.Send(ctx, policy, http.MethodGet, "read", func(context.Context) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Retry-After": {header}},
					Body:       http.NoBody,
				}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		if elapsed := time.Since(start); elapsed != wantWait {
			t.Fatalf("waited %v, want %v", elapsed, wantWait)
		}
		if wantWait > 0 {
			if err != nil || attempts != 2 {
				t.Fatalf("got %v after %d attempts", err, attempts)
			}
			return
		}
		var apiErr *k0rdent.APIError
		if attempts != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("got %v after %d attempts", err, attempts)
		}
	})
}

func TestReadRetryBackoffGrowsAndStopsAtTheCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := behavior.RetryPolicy{Retries: 6, AttemptTimeout: time.Second}
		var times []time.Time
		_, err := behavior.Send(t.Context(), policy, http.MethodHead, "read", func(context.Context) (*http.Response, error) {
			times = append(times, time.Now())
			return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
		})
		var apiErr *k0rdent.APIError
		if len(times) != policy.Retries+1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("got %v after %d attempts", err, len(times))
		}
		for i, maxDelay := range []time.Duration{
			200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond,
			1600 * time.Millisecond, 2 * time.Second, 2 * time.Second,
		} {
			delay := times[i+1].Sub(times[i])
			if delay < maxDelay/2 || delay >= maxDelay {
				t.Errorf("retry %d waited %v, want a delay in [%v, %v)", i+1, delay, maxDelay/2, maxDelay)
			}
		}
	})
}

func TestReadKeepsACompleteAnswerAfterAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second}
		attempts := 0
		got, err := behavior.Call[string](t.Context(), policy, http.MethodGet, "read", func(ctx context.Context) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				<-ctx.Done()
				return jsonAnswer(http.StatusOK, `"late"`), nil
			}
			return jsonAnswer(http.StatusOK, `"fresh"`), nil
		}, http.StatusOK)
		if err != nil || got != "late" || attempts != 1 {
			t.Fatalf("read returned %q, %v after %d attempts", got, err, attempts)
		}
	})
}

func TestCanceledWriteKeepsAnErrorAnswerFromItsTransport(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	retained := &k0rdent.APIError{StatusCode: http.StatusTooManyRequests, RequestID: "delete-429"}
	calls := 0
	answer, err := behavior.Exchange(ctx, behavior.DefaultRetryPolicy(), http.MethodDelete, "delete", func(_ context.Context) (*http.Response, error) {
		calls++
		cancel()
		return nil, retained
	})
	var apiErr *k0rdent.APIError
	if calls != 1 || answer.HTTP != nil || !errors.Is(err, context.Canceled) || !errors.As(err, &apiErr) || apiErr != retained {
		t.Fatalf("requests = %d, response = %+v, error = %v", calls, answer, err)
	}
}

func TestCanceledWriteKeepsACompleteSuccessAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	got, err := behavior.Call[string](ctx, behavior.DefaultRetryPolicy(), http.MethodPost, "create", func(context.Context) (*http.Response, error) {
		attempts++
		answer := jsonAnswer(http.StatusCreated, `"created-id"`)
		answer.Body = cancelOnClose{answer.Body, cancel}
		return answer, nil
	}, http.StatusCreated)
	if got != "created-id" || err != nil || attempts != 1 || ctx.Err() != context.Canceled {
		t.Fatalf("create returned %q, %v after %d attempts with caller error %v", got, err, attempts, ctx.Err())
	}
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

func TestCanceledReadKeepsALateErrorAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	policy := behavior.DefaultRetryPolicy()
	policy.Retries = 0
	_, err := behavior.Send(ctx, policy, http.MethodGet, "read", func(context.Context) (*http.Response, error) {
		cancel()
		return jsonAnswer(http.StatusServiceUnavailable, `{"error":{"code":503,"message":"busy"}}`), nil
	})
	var apiErr *k0rdent.APIError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &apiErr) ||
		apiErr.Operation != "read" || apiErr.StatusCode != http.StatusServiceUnavailable ||
		apiErr.RequestID != "server-answer" || apiErr.Message != "busy" {
		t.Fatalf("read returned %v, want cancellation with the complete server error", err)
	}
}

func jsonAnswer(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"server-answer"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestExchangeKeepsOnlyCompleteServiceErrorResponses(t *testing.T) {
	const missing = `{"error":{"code":404,"message":"gone"}}`
	for _, tc := range []struct {
		name     string
		body     io.Reader
		complete bool
	}{
		{name: "complete", body: strings.NewReader(missing), complete: true},
		{name: "interrupted", body: io.MultiReader(strings.NewReader(missing), iotest.ErrReader(io.ErrUnexpectedEOF))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{}, http.MethodGet, "read",
				func(context.Context) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{"X-Request-Id": {"read-request"}},
						Body:       io.NopCloser(tc.body),
					}, nil
				})
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.RequestID != "read-request" {
				t.Fatalf("read returned %+v, %v", answer, err)
			}
			if tc.complete {
				if answer.HTTP == nil || string(answer.Body) != missing || !errors.Is(err, k0rdent.ErrNotFound) {
					t.Fatalf("complete answer = %+v, %v", answer, err)
				}
				return
			}
			if answer.HTTP != nil || answer.Body != nil || !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, k0rdent.ErrNotFound) {
				t.Fatalf("interrupted answer = %+v, %v", answer, err)
			}
		})
	}
}
