package acceptance

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// retryVerdict is what one apply of a retry showed.
type retryVerdict string

const (
	retryWaited        retryVerdict = "waited"
	retryStillCreating retryVerdict = "still creating"
	retrySettledBefore retryVerdict = "settled before"
	retryTooQuick      retryVerdict = "settled too quickly to show a wait"
)

// readsOutsideTheWait is more than a healthy apply reads before and after its wait.
const readsOutsideTheWait = 10

// judgeRetryApply checks one apply's reads. More reads than the polling
// interval allows indicate that the provider may be polling too often.
func judgeRetryApply(uid string, code int, took, limit, interval time.Duration, reads []createRead) (retryVerdict, error) {
	if interval <= 0 {
		return "", fmt.Errorf("invalid poll interval %s", interval)
	}
	if int64(len(reads))-readsOutsideTheWait > int64(took/interval) {
		return "", fmt.Errorf("too many reads: %d in %s at a %s poll interval", len(reads), took, interval)
	}
	if len(reads) == 0 {
		return "", fmt.Errorf("no cluster reads")
	}
	for _, read := range reads {
		if read.UID != uid {
			return "", fmt.Errorf("read UID %q, want %q", read.UID, uid)
		}
	}
	first, last := reads[0].State, reads[len(reads)-1].State
	switch code {
	case 0:
		if !slices.ContainsFunc(reads, func(read createRead) bool { return read.State != "active" }) {
			return retrySettledBefore, nil
		}
		if first == "creating" && last == "active" {
			return retryCreatingWait(reads, interval), nil
		}
	case 1:
		if took < limit {
			return "", fmt.Errorf("exited in %s, before the create timeout of %s", took, limit)
		}
		if len(reads) >= 2 && first == "creating" && last == "creating" {
			return retryStillCreating, nil
		}
	default:
		return "", fmt.Errorf("unexpected apply exit code %d", code)
	}
	return "", fmt.Errorf("apply exited %d after %d reads, first %q and last %q", code, len(reads), first, last)
}

// retryCreatingWait counts a wait only if the apply read creating at least twice, a
// poll interval apart, before active. One slow read can't look like that.
func retryCreatingWait(reads []createRead, interval time.Duration) retryVerdict {
	var creatingSpan time.Duration
	for _, read := range reads[1:] {
		switch read.State {
		case "creating":
			creatingSpan = read.at.Sub(reads[0].at)
		case "active":
			if creatingSpan >= interval {
				return retryWaited
			}
			return retryTooQuick
		}
	}
	return retryTooQuick
}

func TestPipelineRetryApplyVerdict(t *testing.T) {
	t.Parallel()
	const uid = "cluster-uid"
	creating := createRead{UID: uid, State: "creating"}
	active := createRead{UID: uid, State: "active"}
	flood := append(slices.Repeat([]createRead{creating}, 264), active)
	wrongUID := createRead{UID: "other-uid", State: "creating"}
	for _, tc := range []struct {
		name        string
		code        int
		took, limit time.Duration
		reads       []createRead
		apart       time.Duration // between two reads, half a second if zero
		readTimes   []time.Duration
		want        retryVerdict
		wantErr     string
	}{
		{name: "healthy wait", took: 4 * time.Second, reads: append(slices.Repeat([]createRead{creating}, 6), active), want: retryWaited},
		{name: "at the read limit", took: 4 * time.Second, reads: append(slices.Repeat([]createRead{creating}, 13), active), want: retryWaited},
		{name: "one read over the limit", took: 4 * time.Second, reads: append(slices.Repeat([]createRead{creating}, 14), active), wantErr: "too many reads"},
		{name: "polls without waiting", took: 4 * time.Second, reads: flood, wantErr: "too many reads"},
		{name: "settled at once", took: time.Second, apart: 5 * time.Millisecond, reads: []createRead{creating, active}, want: retryTooQuick},
		{name: "settled just within the interval", took: time.Second, apart: 999 * time.Millisecond, reads: []createRead{creating, active}, want: retryTooQuick},
		{name: "settled after exactly one interval", took: time.Second, reads: []createRead{creating, active},
			readTimes: []time.Duration{0, time.Second}, want: retryTooQuick},
		{name: "creating reads exactly one interval apart", took: 2 * time.Second, reads: []createRead{creating, creating, active},
			readTimes: []time.Duration{0, time.Second, 2 * time.Second}, want: retryWaited},
		{name: "creating reads too close despite late active", took: 3 * time.Second, reads: []createRead{creating, creating, active},
			readTimes: []time.Duration{0, 999 * time.Millisecond, 2999 * time.Millisecond}, want: retryTooQuick},
		{name: "one creating read before a slow active read", took: 2 * time.Second, reads: []createRead{creating, active},
			readTimes: []time.Duration{0, 2 * time.Second}, want: retryTooQuick},
		{name: "active read again much later", took: 4 * time.Second, apart: 400 * time.Millisecond, reads: []createRead{creating, active, active, active}, want: retryTooQuick},
		{name: "already active", reads: []createRead{active, active}, want: retrySettledBefore},
		{name: "no reads", wantErr: "no cluster reads"},
		{name: "wrong UID in the middle", reads: []createRead{creating, wrongUID, active}, wantErr: "other-uid"},
		{name: "gave up early", code: 1, took: 200 * time.Millisecond, limit: 3 * time.Second, reads: []createRead{creating, creating}, wantErr: "before the create timeout"},
		{name: "timed out with too many reads", code: 1, took: 3 * time.Second, limit: 3 * time.Second, reads: slices.Repeat([]createRead{creating}, 265), wantErr: "too many reads"},
		{name: "healthy long timeout", code: 1, took: 20 * time.Minute, limit: 20 * time.Minute, reads: slices.Repeat([]createRead{creating}, 1200), want: retryStillCreating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reads, began := slices.Clone(tc.reads), time.Now()
			for i := range reads {
				elapsed := time.Duration(i) * cmp.Or(tc.apart, 500*time.Millisecond)
				if tc.readTimes != nil {
					elapsed = tc.readTimes[i]
				}
				reads[i].at = began.Add(elapsed)
			}
			got, err := judgeRetryApply(uid, tc.code, tc.took, tc.limit, time.Second, reads)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("verdict = %q, error = %v, want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("verdict = %q, error = %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestAccRetryVerdict_OneCreateSettlesBetweenApplies(t *testing.T) {
	fakeOnly(t, "it controls when the create settles")
	t.Parallel()
	for _, tc := range []struct {
		name        string
		beforeApply bool
	}{
		{name: "before plan"},
		{name: "after plan", beforeApply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runs := map[*pipelineRun]bool{}
			runPipelineCreatingRetries(t, false, func(p *pipelineRun, hold *creatingHold, beforeApply bool) {
				runs[p] = true
				if len(runs) == 1 && beforeApply == tc.beforeApply && !hold.released.Load() {
					hold.released.Store(true)
					p.wait("active")
				}
			})
			creates := 0
			for p := range runs {
				creates += p.recorder.createCount() - p.recorder.refusedSeedCount()
			}
			if len(runs) != 2 || creates != 2 {
				t.Fatalf("%d runs sent %d creates, want two runs with one create each", len(runs), creates)
			}
		})
	}
}
