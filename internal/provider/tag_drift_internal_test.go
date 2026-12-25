package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// evidenceKeys is the private data every write is checked against.
var evidenceKeys = []string{
	uidKey.name, tagsKey.name, ownershipReceiptKey.name, createRecordKey.name, unsettledCreateKey.name,
}

func ownershipEvidence(t *testing.T, private []byte) map[string]string {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatal(err)
	}
	held := map[string]string{}
	for _, name := range evidenceKeys {
		held[name] = string(keys[name])
	}
	return held
}

// A create the run interrupted can lose its ownership tags before the next
// refresh. That refresh records the progress it reads, and keeps the evidence
// and the unfinished create's marker, so nothing is written.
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
				before := ownershipEvidence(t, made.private)
				if made.state.IsNull() || before[unsettledCreateKey.name] == "" || before[tagsKey.name] == "" {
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
				after := ownershipEvidence(t, private)
				for _, name := range evidenceKeys {
					if after[name] != before[name] {
						t.Errorf("refresh changed %s from %s to %s", name, before[name], after[name])
					}
				}
				if again, held := r.read(state, private); !again.Equal(state) || !bytes.Equal(held, private) {
					t.Error("a second refresh changed the row again")
				}

				refused := r.apply(t.Context(), state, r.plan(state, private))
				if len(diagnosticErrors(refused.diags)) == 0 {
					t.Error("apply accepted an object whose ownership tags are gone")
				}
				gone := r.destroy(state, private)
				if len(diagnosticErrors(gone.diags)) == 0 || gone.state.IsNull() {
					t.Errorf("destroy dropped an object whose ownership tags are gone: %s", protoDiagText(gone.diags))
				}
				if p.sent(http.MethodPatch, "") != 0 || p.sent(http.MethodDelete, "") != 0 || p.sent(http.MethodPost, "/cancel") != 0 {
					t.Errorf("a write reached the platform: %v", p.requests)
				}
			})
		}
	}
}
