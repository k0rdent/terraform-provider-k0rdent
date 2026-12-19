package testwait

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUntilChecksTheConditionAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	checks := 0
	if !Until(ctx, time.Millisecond, func() bool {
		checks++
		return checks == 2
	}) || checks != 2 {
		t.Fatalf("the condition was checked %d times, want two", checks)
	}
}

func TestUntilStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	checks := 0
	if Until(ctx, time.Hour, func() bool {
		checks++
		cancel()
		return false
	}) || checks != 1 {
		t.Fatalf("checked the canceled condition %d times, want one", checks)
	}
}

func TestRetryStopsAfterSuccess(t *testing.T) {
	var attempts []int
	if !Retry(t.Context(), 3, 0, func(attempt int) (bool, time.Duration) {
		attempts = append(attempts, attempt)
		return attempt == 2, 0
	}) || len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 {
		t.Fatalf("attempts = %v, want success after [1 2]", attempts)
	}
}

func TestWithinCannotAcceptLateSuccess(t *testing.T) {
	start := time.Now()
	if Within(t.Context(), time.Millisecond, 0, func(context.Context) bool {
		timer := time.NewTimer(20 * time.Millisecond)
		defer timer.Stop()
		<-timer.C
		return true
	}) {
		t.Fatalf("Within returned true after callback took at least 20ms on a 1ms deadline, elapsed=%v", time.Since(start))
	}
}

func TestWithinDeadlineReleasesBlockedRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	start := time.Now()
	if Within(t.Context(), 20*time.Millisecond, 0, func(ctx context.Context) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Do(req)
		if err == nil {
			_ = resp.Body.Close()
			return true
		}
		return false
	}) {
		t.Fatal("Within accepted a request that outlived its deadline")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("deadline did not release the blocked request, elapsed=%v", elapsed)
	}
}

func TestRetryKeepsTheAttemptLimit(t *testing.T) {
	var attempts []int
	if Retry(t.Context(), 3, 0, func(attempt int) (bool, time.Duration) {
		attempts = append(attempts, attempt)
		return false, 0
	}) || len(attempts) != 3 || attempts[0] != 1 || attempts[1] != 2 || attempts[2] != 3 {
		t.Fatalf("attempts = %v, want [1 2 3]", attempts)
	}
}
