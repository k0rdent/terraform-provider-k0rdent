package hardwareturn

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestGrowWaitsForItsOwnGrant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	test, desk := &Turn{dir: dir}, &Desk{Dir: dir}
	grown := func(limit time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		return test.Grow(ctx)
	}
	if err := grown(poll); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("grew without a grant: %v", err)
	}
	first, err := desk.Next()
	if err != nil || first == nil || !first.Peak {
		t.Fatalf("first request %+v, %v", first, err)
	}
	if err := desk.Grant(*first); err != nil {
		t.Fatal(err)
	}
	if err := test.Shrink(); err != nil {
		t.Fatal(err)
	}
	if back, err := desk.Next(); err != nil || back == nil || back.Peak {
		t.Fatalf("shrink request %+v, %v", back, err)
	}
	if again, err := desk.Next(); again != nil || err != nil {
		t.Fatalf("the same request came twice: %+v, %v", again, err)
	}
	// The earlier grant is still in the file.
	if err := grown(poll); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an old grant let a later growth through: %v", err)
	}
}

func TestARefusalEndsOnlyItsOwnGrowth(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	test, desk := &Turn{dir: dir}, &Desk{Dir: dir}
	if err := test.ask(peak); err != nil {
		t.Fatal(err)
	}
	first, err := desk.Next()
	if err != nil || first == nil {
		t.Fatalf("first request %+v, %v", first, err)
	}
	if err := desk.Refuse(*first); err != nil {
		t.Fatal(err)
	}
	test.seq = 0 // Grow asks under the refused number.
	if err := test.Grow(t.Context()); !errors.Is(err, ErrRefused) {
		t.Fatalf("a refused growth returned %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), poll)
	defer cancel()
	if err := test.Grow(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an old refusal ended a later growth: %v", err)
	}
}

func TestGateNeedsAPass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	desk := &Desk{Dir: dir}
	if passed, err := desk.GatePassed(); passed || err != nil {
		t.Fatalf("passed %t before the test said so, %v", passed, err)
	}
	if err := (&Turn{dir: dir}).PassGate(); err != nil {
		t.Fatal(err)
	}
	if passed, err := desk.GatePassed(); !passed || err != nil {
		t.Fatalf("passed %t, %v", passed, err)
	}
}

func TestNoRunnerMeansNoWait(t *testing.T) {
	t.Parallel()
	turn := &Turn{}
	if err := errors.Join(turn.Grow(t.Context()), turn.Shrink(), turn.PassGate()); err != nil {
		t.Fatal(err)
	}
}

// TestARequestIsRepeatedUntilItIsNoticed checks that the test repeats its
// request until the runner acknowledges it and fails if no acknowledgement
// arrives.
func TestARequestIsRepeatedUntilItIsNoticed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		test, desk := &Turn{dir: dir}, &Desk{Dir: dir}
		var got *Request
		time.AfterFunc(time.Minute+time.Second, func() {
			if err := os.Rename(filepath.Join(dir, requestFile), filepath.Join(dir, "lost")); err != nil {
				t.Error(err)
			}
		})
		time.AfterFunc(time.Minute+2*poll, func() {
			var err error
			if got, err = desk.Next(); err != nil || got == nil {
				t.Errorf("the lost request didn't come again: %+v, %v", got, err)
			}
		})
		time.AfterFunc(5*time.Hour, func() {
			if again, err := desk.Next(); again != nil || err != nil {
				t.Errorf("a noticed request came twice: %+v, %v", again, err)
			}
			if err := desk.Grant(*got); err != nil {
				t.Error(err)
			}
		})
		if err := test.Grow(t.Context()); err != nil {
			t.Errorf("a noticed request ended with %v", err)
		}
		asked := time.Now()
		if err := test.Grow(t.Context()); err == nil || !strings.Contains(err.Error(), "didn't notice") || time.Since(asked) < noticeLimit {
			t.Errorf("after %s without a runner Grow returned %v", time.Since(asked), err)
		}
	})
}

func TestARequestIsNotTakenWithoutItsNotice(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	test, desk := &Turn{dir: dir}, &Desk{Dir: dir}
	if err := errors.Join(test.ask(peak), os.Mkdir(filepath.Join(dir, noticeFile), 0o700)); err != nil {
		t.Fatal(err)
	}
	if got, err := desk.Next(); got != nil || err == nil {
		t.Fatalf("took %+v without telling the test: %v", got, err)
	}
	if err := os.Remove(filepath.Join(dir, noticeFile)); err != nil {
		t.Fatal(err)
	}
	if got, err := desk.Next(); got == nil || err != nil {
		t.Errorf("the request didn't come again: %v", err)
	}
}

func TestADeskKnowsItsTestsClusters(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	test, desk := &Turn{dir: dir}, &Desk{Dir: dir}
	if made, err := desk.Made(); err != nil || len(made) != 0 {
		t.Fatalf("a new test has %v, %v", made, err)
	}
	if err := errors.Join(test.Made("AAAA"), test.Made("bbbb"), (&Turn{}).Made("cccc")); err != nil {
		t.Fatal(err)
	}
	if made, err := desk.Made(); err != nil || strings.Join(made, " ") != "aaaa bbbb" {
		t.Errorf("the desk lists %v, %v", made, err)
	}
}
