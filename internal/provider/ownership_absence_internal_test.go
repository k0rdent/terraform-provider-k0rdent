package provider

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestOwnershipAfterUnmarkedRefresh(t *testing.T) {
	for _, tc := range []transferCase{
		{"unchanged", "", false, false},
		{"token", createTokenTag(), false, false},
		{"receipt", derivedOwnershipTag, false, false},
		{"token_after_refresh", createTokenTag(), true, false},
		{"receipt_after_refresh", derivedOwnershipTag, true, false},
		{"token_edit", createTokenTag(), true, true},
		{"receipt_edit", derivedOwnershipTag, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkTransfer(t, tc)
		})
	}
}

type transferCase struct {
	name, key     string
	refresh, edit bool
}

func checkTransfer(t *testing.T, tc transferCase) {
	t.Helper()
	p, r, state, private := legacyFixture(t, "network", "match")
	delete(p.body, "tags")
	state, private = r.read(state, private)
	checkUnmarkedNetwork(t, private)
	route := "/v1/regions/test/projects/elsewhere/networking/networks/" + p.id
	p.answer = func(req *http.Request, _ map[string]any) {
		if req.Method == http.MethodDelete {
			if req.URL.Path != route {
				t.Errorf("unexpected DELETE path %s", req.URL.Path)
			}
			p.reap()
		}
	}
	if tc.key != "" {
		p.body["tags"] = map[string]any{tc.key: "new-owner"}
	}
	if tc.refresh {
		refreshed, saved := r.read(state, private)
		checkRetainedNetwork(t, state, private, refreshed, saved)
		state, private = refreshed, saved
	}
	var got applied
	if tc.edit {
		r.config = withValues(t, r.config, map[string]tftypes.Value{"display_name": str("edited")})
		got = r.apply(t.Context(), state, r.plan(state, private))
	} else {
		got = r.destroy(state, private)
	}
	checkTransferResult(t, tc, p, got, route, state, private)
}
func checkTransferResult(t *testing.T, tc transferCase, p *slowPlatform, got applied, route string, state tftypes.Value, private []byte) {
	t.Helper()
	if tc.key == "" {
		if len(diagnosticErrors(got.diags)) != 0 || !got.state.IsNull() || p.sent("DELETE", route) != 1 || p.sent("DELETE", "") != 1 {
			t.Fatalf("unexpected control result %v", got.diags)
		}
		return
	}
	if tc.key == derivedOwnershipTag && !tc.edit {
		checkSupersededNetwork(t, p, got)
		return
	}
	verifyTransferRefusal(t, p, got, state, private)
}
func checkSupersededNetwork(t *testing.T, p *slowPlatform, got applied) {
	t.Helper()
	if p.sent("DELETE", "") != 0 || p.sent("PATCH", "") != 0 {
		t.Error("sent a mutation after receipt transfer")
	}
	if len(diagnosticErrors(got.diags)) != 0 || !got.state.IsNull() || len(got.private) != 0 || !strings.Contains(protoDiagText(got.diags), "The replacement adopted the same object") {
		t.Fatalf("expected a transfer warning and removal of the old state, got null=%v, private length=%d, diagnostics=%v", got.state.IsNull(), len(got.private), protoDiagText(got.diags))
	}
}
func checkUnmarkedNetwork(t *testing.T, private []byte) {
	t.Helper()
	var fields map[string][]byte
	if err := json.Unmarshal(private, &fields); err != nil {
		t.Fatal(err)
	}
	var pair map[string]any
	if err := json.Unmarshal(fields["ownership_digests"], &pair); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(pair, map[string]any{"Token": "", "Receipt": ""}) {
		t.Fatal("expected explicit absence of both ownership values")
	}
}
func checkRetainedNetwork(t *testing.T, state tftypes.Value, private []byte, got tftypes.Value, saved []byte) {
	t.Helper()
	if state.IsNull() || !got.Equal(state) {
		t.Error("changed the refreshed network state")
	}
	if !bytes.Equal(private, saved) {
		t.Error("changed the retained private record")
	}
	checkUnmarkedNetwork(t, saved)
}
func verifyTransferRefusal(t *testing.T, p *slowPlatform, got applied, state tftypes.Value, private []byte) {
	t.Helper()
	if p.sent("DELETE", "") != 0 || p.sent("PATCH", "") != 0 {
		t.Error("sent a mutation after transfer")
	}
	errs := diagnosticErrors(got.diags)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), "changed") {
		t.Errorf("expected an ownership error, got %v", errs)
	}
	checkRetainedNetwork(t, state, private, got.state, got.private)
}
