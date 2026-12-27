package provider

import (
	"context"
	"sync"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A create of our own can stop before its object is ready. An interrupt, or a
// timeout with `on_create_timeout = "keep"`, saves an untainted row, and the
// next apply waits for the same object. Any other timeout taints the row.

// stoppedCreate is a way for a create to stop early.
type stoppedCreate struct {
	name      string
	onTimeout any
	interrupt bool
	tainted   bool
}

func stoppedCreates() []stoppedCreate {
	return []stoppedCreate{
		{name: "timeout with keep", onTimeout: createTimeoutKeeps},
		{name: "timeout", tainted: true},
		{name: "interrupt", interrupt: true},
	}
}

// staysCreating shows the object of the provider's create as `creating`.
func (w *ownedWorld) staysCreating() {
	var once sync.Once
	w.p.gate = func(path string) {
		if path == w.path() && w.sent() != "" {
			once.Do(func() {
				w.p.showAs(w.liveUID(), func(object map[string]any) { object["state"] = creatingState })
			})
		}
	}
}

func TestAStoppedCreateIsFinishedByTheNextApply(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.Subnet, ownership.SecurityGroup} {
		for _, c := range stoppedCreates() {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				w := start(t, kind, ownership.NoRow, ownership.Absent, ownership.TokenProof)
				w.set(map[string]any{onCreateTimeoutAttribute: c.onTimeout})
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				if c.interrupt {
					w.p.interruptAfterCreate(stop)
				} else {
					w.set(map[string]any{nameTimeouts: map[string]any{"create": "3s"}})
				}
				w.staysCreating()
				done := w.core().apply(ctx, nil)
				w.row = done.row
				made := w.liveUID()
				if w.sent() != "create" || w.row == nil || w.boundTo(w.row) != made || w.row.tainted != c.tainted {
					t.Fatalf("sent %q, made %q, and want a row for it with tainted=%t, got %+v: %q", w.sent(), made, c.tainted, w.row, done.applyErrs)
				}
				if c.tainted {
					return // Terraform replaces it.
				}
				if state := rowText(t, w.row, nameState); state == settledState {
					t.Errorf("the row says %q before the object is ready", state)
				}

				w.p.gate = nil
				w.p.showTheTruth()
				w.set(map[string]any{nameTimeouts: nil})
				w.p.forget()
				w.applies()
				w.keeps(made)
				if got := w.sent(); got != "" {
					t.Errorf("the next apply sent %q, want nothing", got)
				}
				w.settled()
			})
		}
	}
}
