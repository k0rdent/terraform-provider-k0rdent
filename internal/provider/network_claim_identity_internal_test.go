package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestNetworkClaimRejectsASwapOnTheFirstPoll(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		field string
		value any
	}{
		{"id", "another-network"},
		{"uid", otherDeleteUID},
		{"tags", map[string]string{createTokenTag(): "another-token"}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			got := applyNetworkClaim(t, func(read int32, body map[string]any) {
				// The lookup matches. Only the first poll sees the swap.
				if read == 2 {
					body[tc.field] = tc.value
				}
			})
			errs := diagnosticErrors(got.diags)
			if !got.state.IsNull() || !strings.Contains(strings.Join(errs, "\n"), "The claimed network did not finish provisioning") {
				t.Fatalf("wanted a refused claim and no state, got null state %t and errors %v", got.state.IsNull(), errs)
			}
		})
	}
}

func applyNetworkClaim(t *testing.T, answer func(int32, map[string]any)) applied {
	t.Helper()
	kind := pendingKinds()["network"]
	config := kind.plan(t, kind.build(&Meta{}))
	config[createTokenAttribute] = str("original-token")
	kind.body["uid"] = heldDeleteUID
	kind.body["tags"] = map[string]string{createTokenTag(): "original-token"}
	platform := &slowPlatform{t: t, id: "n1", state: "active", body: kind.body}
	var applying atomic.Bool
	var reads atomic.Int32
	platform.answer = func(req *http.Request, body map[string]any) {
		if req.Method != http.MethodGet {
			t.Errorf("refused claim sent %s", req.Method)
			return
		}
		if applying.Load() {
			answer(reads.Add(1), body)
		}
	}
	run := newProtocolRun(t, platform.serve().URL, networkResourceSuffix, config, nil)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	applying.Store(true)
	return run.apply(t.Context(), null, plan)
}

func TestNetworkClaimStopsAtALookupWithoutAUID(t *testing.T) {
	t.Parallel()
	got := applyNetworkClaim(t, func(read int32, body map[string]any) {
		if read > 1 {
			t.Error("polled the network after a lookup without a UID")
		}
		delete(body, "uid")
	})
	errs := diagnosticErrors(got.diags)
	if !got.state.IsNull() || !strings.Contains(strings.Join(errs, "\n"), "network lookup returned no UID") {
		t.Fatalf("wanted a missing UID diagnosis and no state, got null state %t and errors %v", got.state.IsNull(), errs)
	}
}
