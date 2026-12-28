package provider

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// How long a read that outlives its operation lasts when nothing answers it.
func TestOutliveOperation(t *testing.T) {
	t.Parallel()
	const never = time.Hour
	for name, tc := range map[string]struct {
		timeout, cancel, read time.Duration // from the start
		want                  time.Duration // from the read
	}{
		"the operation failed":                      {never, never, 0, time.Minute},
		"the operation timed out":                   {time.Second, never, time.Second, time.Minute},
		"the run was cancelled":                     {never, time.Second, time.Second, interruptedReadLimit},
		"the run is cancelled later":                {never, 11 * time.Second, time.Second, 10*time.Second + interruptedReadLimit},
		"cancelled after the timeout":               {time.Second, 2 * time.Second, 3 * time.Second, interruptedReadLimit},
		"cancelled during a read after the timeout": {time.Second, 11 * time.Second, time.Second, 10*time.Second + interruptedReadLimit},
		"cancelled as the read's time ends":         {never, 60 * time.Second, time.Second, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				run, cancelRun := context.WithCancel(t.Context())
				defer cancelRun()
				timer := time.AfterFunc(tc.cancel, cancelRun)
				defer timer.Stop()
				limit := func(context.Context, time.Duration) (time.Duration, diag.Diagnostics) { return tc.timeout, nil }
				outer, stopOuter := withTimeout(run, limit, 0, &diag.Diagnostics{})
				defer stopOuter()
				ctx, stop := withTimeout(outer, limit, 0, &diag.Diagnostics{})
				defer stop()
				<-time.After(tc.read)
				synctest.Wait()
				began := time.Now()
				read, done := outliveOperation(ctx, time.Minute)
				defer done()
				<-read.Done()
				if took := time.Since(began); took != tc.want {
					t.Errorf("the read lasted %s, want %s", took, tc.want)
				}
			})
		})
	}
}

// A deadline that no withTimeout set isn't a cancel either.
func TestOutliveOperationAfterAnotherDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		<-ctx.Done()
		began := time.Now()
		read, done := outliveOperation(ctx, time.Minute)
		defer done()
		<-read.Done()
		if took := time.Since(began); took != time.Minute {
			t.Errorf("the read lasted %s, want a minute", took)
		}
	})
}
