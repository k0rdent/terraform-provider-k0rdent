package testwait

import (
	"context"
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

func TestRetryKeepsTheAttemptLimit(t *testing.T) {
	var attempts []int
	if Retry(t.Context(), 3, 0, func(attempt int) (bool, time.Duration) {
		attempts = append(attempts, attempt)
		return false, 0
	}) || len(attempts) != 3 || attempts[0] != 1 || attempts[1] != 2 || attempts[2] != 3 {
		t.Fatalf("attempts = %v, want [1 2 3]", attempts)
	}
}
