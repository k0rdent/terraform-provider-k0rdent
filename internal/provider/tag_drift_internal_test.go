package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// createEvidenceKeys identifies the private data that records ownership and
// marks creation as unfinished for the next run.
func createEvidenceKeys(t *testing.T, private []byte) (uid string, unsettled bool) {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatal(err)
	}
	return privateUID(t, private), len(keys[unsettledCreateKey.name]) != 0
}

// TestTagDriftDuringUnfinishedCreate checks that the UID still identifies the
// object if it loses its tags before refresh. Refresh must preserve the row
// and the unfinished create marker so both apply and destroy can proceed.
func TestTagDriftDuringUnfinishedCreate(t *testing.T) {
	for _, kind := range []string{"cluster", "network", "security group"} {
		for _, settled := range []bool{false, true} {
			want := creatingState
			if settled {
				want = settledState
			}
			t.Run(kind+"/"+want, func(t *testing.T) {
				p, r := resumableRunWithTimeouts(t, kind, map[string]string{"create": "5s", "update": "1s", "delete": "1s"})
				r.config = withValues(t, r.config, map[string]tftypes.Value{createTokenAttribute: str("token")})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p.interrupt = cancel
				empty := tftypes.NewValue(r.obj, nil)
				made := r.apply(ctx, empty, r.plan(empty, nil))
				uid, unsettled := createEvidenceKeys(t, made.private)
				if made.state.IsNull() || uid == "" || !unsettled {
					t.Fatalf("the interrupted create kept no evidence: %s", protoDiagText(made.diags))
				}

				p.setField("tags", map[string]any{"team": "ui"})
				if settled {
					p.settle()
				}
				state, private := r.read(made.state, made.private)
				if got := stateOf(t, state); got != want {
					t.Errorf("refresh recorded state %q, want %q", got, want)
				}
				if held, waiting := createEvidenceKeys(t, private); held != uid || waiting == settled {
					t.Errorf("refresh recorded UID %q and unsettled = %t, want %q and %t", held, waiting, uid, !settled)
				}
				r.configure() // Terraform refreshes a row once per walk. This is the next one.
				if again, held := r.read(state, private); !again.Equal(state) || !bytes.Equal(held, private) {
					t.Error("a second refresh changed the row again")
				}

				plan := r.plan(state, private)
				p.settle()
				p.setAnswer(func(req *http.Request, _ map[string]any) {
					if req.Method == http.MethodDelete {
						p.reap()
					}
				})
				resumed := r.apply(t.Context(), state, plan)
				if errs := diagnosticErrors(resumed.diags); len(errs) != 0 || stateOf(t, resumed.state) != settledState {
					t.Errorf("the apply didn't finish the create: %v", errs)
				}
				gone := r.destroy(resumed.state, resumed.private)
				if errs := diagnosticErrors(gone.diags); len(errs) != 0 || !gone.state.IsNull() {
					t.Errorf("the destroy didn't remove the object: %v", errs)
				}
				if n := p.sent(http.MethodDelete, ""); n != 1 {
					t.Errorf("sent %d deletes, want one: %v", n, p.requests)
				}
			})
		}
	}
}
