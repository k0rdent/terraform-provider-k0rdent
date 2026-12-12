package provider

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A per-resource `timeouts` block exists to give one slow cluster longer than
// the provider default. Bounding the context again here capped it at that
// default, so raising the block did nothing.
func TestAResourceTimeoutCanExceedTheProviderDefault(t *testing.T) {
	t.Parallel()

	// What withTimeout leaves behind for a resource asking for longer.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	settleAt := time.Now().Add(150 * time.Millisecond)
	err := waitFor(ctx, waitConfig{
		Timeout:  30 * time.Millisecond, // the provider's operation_timeout
		Interval: 10 * time.Millisecond,
	}, "the cluster", func(context.Context) (bool, error) {
		return time.Now().After(settleAt), nil
	})
	if err != nil {
		t.Fatalf("the resource timeout was capped by the provider default: %v", err)
	}
}

// With no deadline from the caller, the provider default still bounds the wait.
func TestTheProviderDefaultStillBoundsAnUnboundedWait(t *testing.T) {
	t.Parallel()

	err := waitFor(context.Background(), waitConfig{
		Timeout:  30 * time.Millisecond,
		Interval: 5 * time.Millisecond,
	}, "the cluster", func(context.Context) (bool, error) { return false, nil })
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("err = %v, want a wait timeout", err)
	}
}

// A deadline that lands during a read is still a timeout, so the caller can say
// the operation may still be running rather than report a failed request.
func TestADeadlineDuringAReadIsATimeout(t *testing.T) {
	err := waitFor(context.Background(), waitConfig{Timeout: 10 * time.Millisecond, Interval: time.Microsecond},
		"a test operation", func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		})
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("waitFor() error = %v, want the timeout sentinel", err)
	}
}

// The timeout names what it waited for after "for", so a description like
// "the cluster to finish creating" reads as a sentence.
func TestATimeoutSaysWhatItWaitedFor(t *testing.T) {
	err := waitFor(context.Background(), waitConfig{Timeout: 10 * time.Millisecond, Interval: time.Microsecond},
		"the cluster to finish creating", func(context.Context) (bool, error) { return false, nil })
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("waitFor() error = %v, want the timeout sentinel", err)
	}
	if !regexp.MustCompile(`: waited \S+ for the cluster to finish creating, `).MatchString(err.Error()) {
		t.Errorf("waitFor() error = %q, want it to say what it waited for", err)
	}
}

// A cluster's failure window counts from its failed operation's completion,
// so a run that reads an old failure reports it at once, whatever its timeout.
// The failure's age is taken on the platform's clock, from the answer's Date
// header, so a platform clock behind the runner's doesn't shorten the window.
func TestTheFailureWindowCountsFromTheOperationsCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// ago is the failure's age and skew the platform's clock less the
		// runner's.
		ago, skew time.Duration
		noDate    bool
		window    time.Duration
		refused   bool
	}{
		{name: "past the window", ago: 3 * time.Minute, refused: true},
		{name: "inside the window", ago: time.Second},
		{name: "platform clock behind the runner's", ago: time.Second, skew: -5 * time.Minute},
		{name: "platform clock ahead of the runner's", ago: 3 * time.Minute, skew: 5 * time.Minute, refused: true},
		{name: "no Date header counts from the first read", ago: 3 * time.Minute, noDate: true},
		{name: "a completion after the Date still converges", ago: -5 * time.Minute, window: 30 * time.Millisecond, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			date := time.Now().Add(tc.skew).Truncate(time.Second)
			state, status, completed := k0rdent.ClusterStateFailed, k0rdent.OperationStatusFailed, date.Add(-tc.ago)
			c := k0rdent.Cluster{State: &state, Operation: &k0rdent.Operation{Status: &status, CompletedAt: &completed}}
			resp := &http.Response{Header: http.Header{"Date": {date.UTC().Format(http.TimeFormat)}}}
			if tc.noDate {
				resp.Header = http.Header{}
			}
			window := tc.window
			if window == 0 {
				window = 2 * time.Minute
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			err := clusterStates.awaitSettled(ctx, waitConfig{Interval: 10 * time.Millisecond, ProvisionalFailureWindow: window},
				"the cluster", func(context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) { return &c, resp, nil, nil })
			if refusedByPlatform(err) != tc.refused || failedWhenStopped(err) == tc.refused {
				t.Errorf("err = %v, want refused %v", err, tc.refused)
			}
		})
	}
}

// The wait on a `failed` cluster can end at its first read, so on_failed says
// where the window starts.
func TestOnFailedSaysWhereTheWindowStarts(t *testing.T) {
	t.Parallel()
	var s resource.SchemaResponse
	(&clusterResource{}).Schema(context.Background(), resource.SchemaRequest{}, &s)
	text := s.Schema.Attributes[onFailedAttribute].GetMarkdownDescription()
	if !strings.Contains(text, "waits up to 2m for the cluster to return to `active`") ||
		!strings.Contains(text, "fails without deleting the cluster") ||
		!strings.Contains(text, "The window starts when the operation that failed the cluster completes") {
		t.Errorf("on_failed's description:\n%s", text)
	}
}
