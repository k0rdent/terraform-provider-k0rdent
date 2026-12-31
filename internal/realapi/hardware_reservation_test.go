package realapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

// reservedMachines puts a kubectl in PATH that runs script before it lists one
// free server and one in use. It returns how often kubectl ran.
func reservedMachines(t *testing.T, script string) func() int {
	t.Helper()
	dir := t.TempDir()
	reads := filepath.Join(dir, "reads")
	const list = `{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[
{"metadata":{"name":"a"},"spec":{"labels":{"k0rdent.io/org_pool":"org-demo"},"phase":"Ready"}},
{"metadata":{"name":"b"},"spec":{"labels":{"k0rdent.io/org_pool":"org-demo"},"phase":"InUse","instanceId":"i"}}]}`
	body := "#!/bin/sh\necho >>\"$READS\"\n" + script + "\ncat <<'JSON'\n" + list + "\nJSON\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH"), "READS": reads,
		"REAL_API_CAPACITY_SOURCE": "org-machines", "REAL_API_KUBE_CONTEXT": "fixture", "K0RDENT_REGION": "region-a",
		"REAL_API_ORGANIZATION_ID": "org-demo", "REAL_API_NODE_BUDGET": "3", "REAL_API_CAPACITY_POOLS": "nico/gpu=2",
	} {
		t.Setenv(key, value)
	}
	return func() int {
		raw, err := os.ReadFile(reads)
		if err != nil {
			return 0
		}
		return strings.Count(string(raw), "\n")
	}
}

const loseOneRead = `[ "$(wc -l <"$READS")" -gt 1 ] || exit 1`

func TestTheReservedNodeBudgetRepeatsAFailedRead(t *testing.T) {
	for _, tc := range []struct {
		name, script, budget string
		want                 int64
		says                 string
	}{
		{"one failed read", loseOneRead, "3", 2, ""},
		{"never readable", "exit 1", "3", 0, "read reserved Machines"},
		{"a wrong setting", "", "9", 0, "REAL_API_NODE_BUDGET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := reservedMachines(t, tc.script)
			t.Setenv("REAL_API_NODE_BUDGET", tc.budget)
			hw := hwRun{preflightRetry: retryWindow{limit: time.Minute, pause: 10 * time.Millisecond}}
			ctx := t.Context()
			if tc.name == "never readable" {
				ctx = endedInTheSecondRead(t, reads)
			}
			got, err := hw.nodeBudget(ctx, nil)
			if got != tc.want || (err == nil) != (tc.says == "") || err != nil && !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("budget %d, %v, want %d and %q", got, err, tc.want, tc.says)
			}
			if tc.budget == "9" {
				if errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("a wrong setting was tried until the limit: %v", err)
				}
			} else if reads() < 2 {
				t.Errorf("read the Machines %d times", reads())
			}
		})
	}
}

// endedInTheSecondRead returns a context that ends once the second read has
// started, so the first one failed on its own however slow the machine is.
func endedInTheSecondRead(t *testing.T, reads func() int) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		defer cancel()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for reads() < 2 {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return ctx
}

func TestAPreflightReadCutOffByItsLimitKeepsTheLastFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 3 * time.Second
		start, reads := time.Now(), 0
		_, err := preflightRead(t.Context(), retryWindow{limit: limit, pause: 10 * time.Millisecond}, func(ctx context.Context) (int, error) {
			if reads++; reads < 3 {
				return 0, fmt.Errorf("%w: no permission", poolcapacity.ErrReservationUnread)
			}
			<-ctx.Done()
			return 0, fmt.Errorf("%w: %w", poolcapacity.ErrReservationUnread, ctx.Err())
		})
		if err == nil || !strings.Contains(err.Error(), "no permission") || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v, want the last failure and the end of the window", err)
		}
		if took := time.Since(start); reads != 3 || took != limit {
			t.Errorf("read %d times in %s, want 3 times in %s", reads, took, limit)
		}
	})
}

// The wait for room reads again after any error, on either source.
func TestTheWaitForReservedRoomRepeatsAFailedRead(t *testing.T) {
	hw := landscape{}.run(t)
	reads := reservedMachines(t, loseOneRead)
	c := &workerCluster{walkthroughRun: walkthroughRun{hw: hw, mode: hwReal}}
	detail, err := c.waitForRoom(t.Context(), 1)
	if err != nil || reads() != 2 || !strings.Contains(detail, "1 free reserved") {
		t.Fatalf("%q, %v after %d reads, want room on the second", detail, err, reads())
	}
	t.Setenv("REAL_API_CAPACITY_WAIT", "1")
	if _, err := c.waitForRoom(t.Context(), 2); err == nil || !strings.Contains(err.Error(), "1 free Machines of 2") {
		t.Fatalf("two servers with one free: %v", err)
	}
}
