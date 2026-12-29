package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// v0.1.0 kept a JSON string under uid, with no digest or resume keys.
func legacyUID(t *testing.T, uid string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string][]byte{"uid": []byte(`"` + uid + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func withoutTokenDigest(t *testing.T, state tftypes.Value) tftypes.Value {
	t.Helper()
	return withValues(t, state.Copy(), map[string]tftypes.Value{tokenDigestAttribute: tftypes.NewValue(tftypes.String, nil)})
}

func TestLegacyOwnership(t *testing.T) {
	for _, kind := range []string{"cluster", "instance group", "network"} {
		for _, scenario := range []string{"match", "another", "no UID", "foreign scope", "refresh and edit", "refresh another"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				checkLegacyOperation(t, kind, scenario)
			})
		}
	}
}

func legacyFixture(t *testing.T, kind, scenario string) (*slowPlatform, *protocolRun, tftypes.Value, []byte) {
	p, r := resumableRun(t, kind)
	p.createState = "active"
	p.body["uid"] = identityHeld
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() || len(diagnosticErrors(f.diags)) != 0 {
		t.Fatal(f.diags)
	}
	state, private := f.state, legacyUID(t, identityHeld)
	if kind != "instance group" {
		state = withoutTokenDigest(t, state) // v0.1.0 recorded none.
	}
	if kind == "network" {
		p.body["tags"] = map[string]any{createTokenTag(): "earlier"}
	} else {
		private = nil // Attribute alone also proves identity.
	}
	if scenario == "another" || scenario == "refresh another" {
		p.body["uid"] = identityOther
	}
	if scenario == "no UID" {
		private = nil
		state = withValues(t, state, map[string]tftypes.Value{"uid": tftypes.NewValue(tftypes.String, nil)})
	}
	if scenario == "foreign scope" {
		p.body["projectId"] = "other"
	}
	return p, r, state, private
}
func watchLegacyWrites(t *testing.T, p *slowPlatform) {
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == http.MethodDelete || req.Method == http.MethodPatch {
			if !strings.HasPrefix(req.URL.Path, "/v1/regions/test/projects/elsewhere/") || !strings.HasSuffix(req.URL.Path, "/"+p.id) || b["uid"] != identityHeld {
				t.Errorf("wrong target %s %v", req.URL.Path, b)
			}
			if req.Method == http.MethodDelete {
				p.reap()
			}
		}
	}

}
func checkLegacyDestroy(t *testing.T, p *slowPlatform, scenario string, got applied) {
	text := protoDiagText(got.diags)
	want := 0
	if scenario == "match" || scenario == "refresh and edit" {
		want = 1
		if len(diagnosticErrors(got.diags)) != 0 || !got.state.IsNull() {
			t.Error(text)
		}
	} else if text == "" {
		t.Error("missing refusal")
	}
	if n := p.sent("DELETE", ""); n != want {
		t.Errorf("DELETEs %d, want %d, %s", n, want, text)
	}
	if scenario == "no UID" && (len(diagnosticErrors(got.diags)) == 0 || !strings.Contains(text, "import")) {
		t.Errorf("missing recovery error: %s", text)
	}
}

func checkLegacyOperation(t *testing.T, kind, scenario string) {
	p, r, state, private := legacyFixture(t, kind, scenario)
	watchLegacyWrites(t, p)
	if strings.HasPrefix(scenario, "refresh") {
		prior := state
		state, private = r.read(state, private)
		if scenario == "refresh another" {
			if kind == "cluster" {
				if !state.Equal(prior) {
					t.Fatal("refresh changed the original cluster")
				}
				got := r.destroy(state, private)
				checkLegacyDestroy(t, p, scenario, got)
				if !got.state.IsNull() || len(diagnosticErrors(got.diags)) != 0 {
					t.Fatal(protoDiagText(got.diags))
				}
				containsAll(t, "destroy", protoDiagText(got.diags), identityHeld, identityOther, "sent nothing to it")
			} else if !state.IsNull() {
				t.Fatal("adopted a replacement")
			}
			return
		}
		r.config = withValues(t, r.config, map[string]tftypes.Value{"display_name": str("edited")})
		g := r.apply(t.Context(), state, r.plan(state, private))
		if len(diagnosticErrors(g.diags)) != 0 || p.sent("PATCH", "") != 1 {
			t.Fatalf("PATCHes %d, %s", p.sent("PATCH", ""), protoDiagText(g.diags))
		}
		state, private = g.state, g.private
	}

	checkLegacyDestroy(t, p, scenario, r.destroy(state, private))
}
