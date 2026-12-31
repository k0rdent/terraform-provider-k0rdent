package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A second create refused while something it depends on is mid-change waits for
// it, within the create's own time. The first create stays unknown either way.
func TestASecondCreateWaitsForWhatIsBusy(t *testing.T) {
	busy := submissionAnswer(409, `{"error":{"code":409,"message":"busy","details":[{"reason":"CONFLICT_IN_USE"}]}}`)
	for name, tc := range map[string]struct {
		busyReads int
		made      bool
		sends     int
	}{
		"settles":       {busyReads: 3, made: true, sends: 3},
		"never settles": {busyReads: 1 << 20, sends: 2},
	} {
		t.Run(name, func(t *testing.T) {
			c, sends, _ := submissionCreate(createAnswer{}, createLookup{})
			c.retryWait.Interval = 10 * time.Millisecond
			reads := 0
			c.busy = newBusyRetry(operationCreateSubnet, c.retryWait, dependency{name: "the pool", busy: []string{"updating"},
				state: func(context.Context) (string, bool, error) {
					if reads++; reads > tc.busyReads {
						return "active", true, nil
					}
					return "updating", true, nil
				}})
			c.send = func(context.Context) createAnswer {
				switch *sends++; *sends {
				case 1:
					return createAnswer{err: errors.New("connection reset")}
				case 2:
					return busy
				}
				return createAnswer{id: c.key.id, uid: "third", resp: submissionAnswer(201, "{}").resp}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			outcome, made, diags := c.run(ctx)
			text := diagText(diags)
			if *sends != tc.sends {
				t.Errorf("%d sends, want %d", *sends, tc.sends)
			}
			if tc.made {
				if outcome != createDone || made.uid != "third" || diags.HasError() {
					t.Errorf("outcome %v, made %+v:\n%s", outcome, made, text)
				}
				return
			}
			if outcome != createFailed || made != (createdAs{}) {
				t.Errorf("outcome %v, made %+v, want a failure with nothing made", outcome, made)
			}
			for _, want := range []string{"the platform refused that create", "waited for it to settle", "may still have accepted the first one"} {
				if !strings.Contains(text, want) {
					t.Errorf("the error doesn't say %q:\n%s", want, text)
				}
			}
		})
	}
}
