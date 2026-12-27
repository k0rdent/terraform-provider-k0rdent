package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestSDKAutomaticMintRejectsAnUnsupportedTokenType(t *testing.T) {
	const invalidType = "synthetic-unusable-token-type"
	var calls int
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodPost || calls != 1 {
			t.Fatalf("unexpected request to %s %s after the invalid mint", req.Method, req.URL.Path)
		}
		return sdkJSONReply(http.StatusOK,
			`{"access_token":"synthetic-bearer","token_type":"`+invalidType+`","expires_in":900}`), nil
	})
	credential := k0rdent.NewServiceAccountCredential("test-client", "test-secret", nil)
	client, err := sdk.New("https://example.test", k0rdent.WithCredential(credential), k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
	if !errors.Is(err, k0rdent.ErrTokenMint) || !strings.Contains(err.Error(), "token_type") ||
		strings.Contains(err.Error(), invalidType) || calls != 1 {
		t.Fatalf("automatic mint returned %v after %d calls", err, calls)
	}
}

func TestSDKAutomaticMintDistinguishesItsDeadlineWithoutReplayingTheMint(t *testing.T) {
	for _, test := range []struct {
		name        string
		deadline    time.Duration
		httpTimeout *time.Duration
		want        error
		notWant     error
	}{
		{"attempt deadline", 2 * time.Second, nil, k0rdent.ErrAttemptTimeout, context.DeadlineExceeded},
		{"caller deadline", 500 * time.Millisecond, nil, context.DeadlineExceeded, k0rdent.ErrAttemptTimeout},
		{"HTTP client timeout", 2 * time.Second, new(250 * time.Millisecond), k0rdent.ErrAttemptTimeout, context.DeadlineExceeded},
		{"disabled read cap", 2 * time.Second, new(time.Duration(0)), context.DeadlineExceeded, k0rdent.ErrAttemptTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int
				transport := transportFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != http.MethodPost || calls != 1 {
						t.Errorf("unexpected request to %s %s", req.Method, req.URL.Path)
						return nil, errors.New("unexpected request after mint")
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				credential := k0rdent.NewServiceAccountCredential("test-client", "test-secret", nil)
				policy := sdk.RetryPolicy{Retries: 2, AttemptTimeout: time.Second}
				options := []k0rdent.Option{k0rdent.WithCredential(credential), k0rdent.WithTransport(transport)}
				if test.httpTimeout != nil {
					options = append(options, k0rdent.WithTimeout(*test.httpTimeout))
				}
				client, err := sdk.NewWithRetryPolicy("https://example.test", policy, options...)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), test.deadline)
				defer cancel()
				_, err = client.GetCluster(ctx, "us-texas-1", "demo", "example", nil)
				if calls != 1 || !errors.Is(err, k0rdent.ErrTokenMint) || !errors.Is(err, test.want) || errors.Is(err, test.notWant) {
					t.Fatalf("automatic mint returned %v after %d calls, want one mint ending with %v", err, calls, test.want)
				}
			})
		})
	}
}

func TestSDKWaitContinuesAfterAnInjectedHTTPClientTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts int
		httpClient := &http.Client{
			Timeout: 250 * time.Millisecond,
			Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				attempts++
				if attempts == 1 {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return sdkJSONReply(http.StatusOK, `{"id":"example","type":"evpn","evpn":{"type":"l2vpn"},"state":"active"}`), nil
			}),
		}
		policy := sdk.RetryPolicy{AttemptTimeout: time.Second}
		client, err := sdk.NewWithRetryPolicy("https://example.test", policy, k0rdent.WithBaseHTTPClient(httpClient))
		if err != nil {
			t.Fatal(err)
		}
		if httpClient.Timeout != 250*time.Millisecond {
			t.Fatalf("the caller's HTTP timeout changed to %v", httpClient.Timeout)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		start := time.Now()
		got, err := client.WaitForNetwork(ctx, "us-texas-1", "demo", "example", 10*time.Millisecond)
		if err != nil || got.ID != "example" || attempts != 2 {
			t.Fatalf("wait returned %+v, %v after %d attempts", got, err, attempts)
		}
		if elapsed := time.Since(start); elapsed != 260*time.Millisecond {
			t.Fatalf("wait took %v, want the 250ms HTTP timeout and 10ms poll interval", elapsed)
		}
	})
}

func TestSDKDoesNotSendTheWriteAfterACompletedMintOutlivesTheCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var operations []string
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		operation, _ := k0rdent.OperationIDFromContext(req.Context())
		operations = append(operations, operation)
		if operation == "mintToken" {
			cancel()
			return sdkJSONReply(http.StatusOK, `{"access_token":"synthetic-bearer","token_type":"Bearer","expires_in":900}`), nil
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	credential := k0rdent.NewServiceAccountCredential("test-client", "test-secret", nil)
	client, err := sdk.New("https://example.test", k0rdent.WithCredential(credential), k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	err = client.DeleteNetwork(ctx, "us-texas-1", "demo", "example")
	var apiErr *k0rdent.APIError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &apiErr) ||
		apiErr.Operation != "deleteNetwork" || apiErr.StatusCode != 0 || !slices.Equal(operations, []string{"mintToken"}) {
		t.Fatalf("delete returned %v after operations %v", err, operations)
	}
}

func TestSDKRetryBudgetAndCancellationKeepResponse(t *testing.T) {
	for _, test := range []struct {
		name    string
		retries int
	}{
		{"no retries", 0},
		{"cancellation during backoff", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var requests int
				transport := transportFunc(func(*http.Request) (*http.Response, error) {
					requests++
					if requests != 1 {
						t.Fatalf("unexpected read attempt %d", requests)
					}
					response := sdkJSONReply(http.StatusServiceUnavailable, `{"error":{"code":503,"message":"busy","requestId":"read-last"}}`)
					if test.retries > 0 {
						response.Header.Set("Retry-After", "10")
						time.AfterFunc(time.Second, cancel)
					}
					return response, nil
				})
				policy := sdk.RetryPolicy{Retries: test.retries, AttemptTimeout: time.Second, MaxRetryAfter: time.Minute}
				client, err := sdk.NewWithRetryPolicy("https://example.test", policy, k0rdent.WithTransport(transport))
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				_, err = client.GetCluster(ctx, "us-texas-1", "demo", "example", nil)
				var apiErr *k0rdent.APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.RequestID != "read-last" || requests != 1 {
					t.Fatalf("requests %d, error %v", requests, err)
				}
				if test.retries > 0 && (!errors.Is(err, context.Canceled) || time.Since(started) != time.Second) {
					t.Fatalf("cancel after %s returned %v", time.Since(started), err)
				}
			})
		})
	}
}

func TestSDKReadRetriesAfterAnAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var attempts int
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return sdkJSONReply(http.StatusOK, `{"id":"example"}`), nil
		})
		policy := sdk.RetryPolicy{Retries: 1, AttemptTimeout: time.Second}
		client, err := sdk.NewWithRetryPolicy("https://example.test", policy, k0rdent.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.GetCluster(ctx, "us-texas-1", "demo", "example", nil)
		if err != nil || got.Id != "example" || attempts != 2 || ctx.Err() != nil {
			t.Fatalf("read returned %q, %v after %d attempts, caller context %v", got.Id, err, attempts, ctx.Err())
		}
	})
}

func TestSDKRetryRenewsBearerWithoutChangingCallerHTTPClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mints, reads atomic.Int32
		releaseRefresh := make(chan struct{})
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1/regions/global/auth/token" {
				if req.Method != http.MethodPost || req.Header.Get("Authorization") != "" {
					t.Error("token mint must use POST without a bearer header")
				}
				mint := mints.Add(1)
				if mint == 3 {
					<-releaseRefresh
				}
				return sdkJSONReply(http.StatusOK, fmt.Sprintf(`{"access_token":"token-%d","expires_in":1,"token_type":"Bearer"}`, mint)), nil
			}
			if req.Method != http.MethodGet || req.URL.Path != "/v1/regions/us-texas-1/projects/demo/compute/clusters/example" {
				t.Errorf("unexpected operation %s %s", req.Method, req.URL.Path)
			}
			read := reads.Add(1)
			wantBearer := "Bearer token-3"
			switch read {
			case 1:
				wantBearer = "Bearer token-1"
			case 2:
				wantBearer = "Bearer token-2"
			}
			if req.Header.Get("Authorization") != wantBearer {
				t.Errorf("read %d did not use its expected bearer", read)
			}
			if read == 1 {
				response := sdkJSONReply(http.StatusTooManyRequests, `{"error":{"code":429,"message":"busy"}}`)
				response.Header.Set("Retry-After", "2")
				return response, nil
			}
			return sdkJSONReply(http.StatusOK, `{"id":"example"}`), nil
		})
		callerClient := &http.Client{Transport: &transport, Timeout: 5 * time.Second}
		credential := k0rdent.NewServiceAccountCredential("fixture-client", "fixture-secret", nil)
		client, err := sdk.New("https://example.test", k0rdent.WithBaseHTTPClient(callerClient), k0rdent.WithCredential(credential))
		if err != nil {
			t.Fatal(err)
		}
		read := func() {
			cluster, err := client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
			if err != nil || cluster.Id != "example" {
				t.Errorf("GetCluster returned %q, %v", cluster.Id, err)
			}
		}
		read()
		<-time.After(time.Second)
		const concurrent = 100
		var calls sync.WaitGroup
		for range concurrent {
			calls.Go(read)
		}
		synctest.Wait()
		close(releaseRefresh)
		calls.Wait()
		if mints.Load() != 3 || reads.Load() != concurrent+2 {
			t.Fatalf("got %d token mints and %d reads", mints.Load(), reads.Load())
		}
		if callerClient.Transport != &transport || callerClient.Timeout != 5*time.Second || callerClient.CheckRedirect != nil {
			t.Fatal("SDK changed the supplied HTTP client")
		}
	})
}

func sdkJSONReply(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestSDKRetriesUnavailableNamedReads(t *testing.T) {
	for _, tc := range []struct {
		operation, body string
		read            func(context.Context, *sdk.Client) (string, error)
	}{
		{"getNetwork", `{"id":"sample","type":"evpn","evpn":{"type":"l2vpn"}}`, func(ctx context.Context, client *sdk.Client) (string, error) {
			value, err := client.GetNetwork(ctx, "region", "project", "sample")
			return value.ID, err
		}},
		{"getServiceAccount", `{"id":"sample"}`, func(ctx context.Context, client *sdk.Client) (string, error) {
			value, err := client.GetServiceAccount(ctx, "org", "sample")
			return value.Id, err
		}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					operation, _ := k0rdent.OperationIDFromContext(req.Context())
					if req.Method != http.MethodGet || operation != tc.operation || calls > 2 {
						t.Fatalf("unexpected request %d: %s %s", calls, req.Method, operation)
					}
					if calls == 1 {
						return sdkJSONReply(http.StatusServiceUnavailable, `{"message":"unavailable"}`), nil
					}
					return sdkJSONReply(http.StatusOK, tc.body), nil
				})))
				if err != nil {
					t.Fatal(err)
				}
				id, err := tc.read(t.Context(), client)
				if calls != 2 || id != "sample" || err != nil {
					t.Fatalf("read after %d requests returned %q, %v", calls, id, err)
				}
			})
		})
	}
}

func TestSDKDoesNotRetryAnEditedWriteWithoutResponseMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != http.MethodPost {
				t.Fatalf("request editor produced method %s, want POST", req.Method)
			}
			return sdkJSONReply(http.StatusServiceUnavailable, `{"message":"unavailable"}`), nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.GetNetwork(t.Context(), "region", "project", "sample", func(_ context.Context, req *http.Request) error {
			req.Method = http.MethodPost
			return nil
		})
		var apiErr *k0rdent.APIError
		if calls != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("edited POST made %d attempts and returned %v, want one attempt", calls, err)
		}
	})
}

func TestSDKNetworkRetryBudget(t *testing.T) {
	tests := []struct {
		operation string
		method    string
		attempts  int
		call      func(context.Context, *sdk.Client) (sdk.Network, error)
	}{
		{"getNetwork", http.MethodGet, 3, func(ctx context.Context, client *sdk.Client) (sdk.Network, error) {
			return client.GetNetwork(ctx, "region", "project", "sample")
		}},
		{"updateNetwork", http.MethodPatch, 1, func(ctx context.Context, client *sdk.Client) (sdk.Network, error) {
			return client.UpdateNetwork(ctx, "region", "project", "sample", sdk.NetworkUpdateRequest{})
		}},
	}
	for _, test := range tests {
		t.Run(test.operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				transport := transportFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != test.method || calls > test.attempts {
						t.Fatalf("unexpected request %d: %s %s", calls, req.Method, req.URL)
					}
					reply := sdkJSONReply(http.StatusServiceUnavailable, "{}")
					reply.Header.Set("X-Request-Id", "network-unavailable")
					return reply, nil
				})
				client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
				if err != nil {
					t.Fatal(err)
				}
				network, err := test.call(t.Context(), client)
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != test.operation || failure.StatusCode != http.StatusServiceUnavailable ||
					failure.RequestID != "network-unavailable" || calls != test.attempts || network.ID != "" {
					t.Fatalf("network call after %d requests returned %+v, %v", calls, network, err)
				}
			})
		})
	}
}

func TestSDKDoesNotRetryUnavailableSecurityGroupCreation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != http.MethodPost || calls > 1 {
				t.Fatalf("unexpected create request %d: %s %s", calls, req.Method, req.URL)
			}
			answer := sdkJSONReply(http.StatusServiceUnavailable, `{"message":"unavailable"}`)
			answer.Header.Set("X-Request-Id", "security-group-create")
			return answer, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		var request sdk.SecurityGroupCreateRequest
		request.Id = new("wanted")
		_, err = client.CreateSecurityGroup(t.Context(), "region", "project", request)
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if calls != 1 || !ok || failure.Operation != "createSecurityGroup" || failure.StatusCode != http.StatusServiceUnavailable ||
			failure.RequestID != "security-group-create" {
			t.Fatalf("create after %d requests returned %v", calls, err)
		}
	})
}
