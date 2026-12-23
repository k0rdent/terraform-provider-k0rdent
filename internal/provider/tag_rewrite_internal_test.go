package provider

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSecurityGroupTagRewrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		value      any
		concurrent bool
	}{
		{"large number", json.Number("9007199254740993"), false},
		{"concurrent addition", "outside", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			tags := map[string]any{"team": "old"}
			var patch struct{ Tags map[string]any }
			p := &protocolHandlerProvider{
				aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, t: t,
				handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					switch req.Method {
					case http.MethodGet:
						reads++
						// An outside writer adds a key between preflight and the last tag read.
						if patch.Tags == nil && (!tc.concurrent || reads == 2) {
							tags["external"] = tc.value
						}
					case http.MethodPatch:
						dec := json.NewDecoder(req.Body)
						dec.UseNumber()
						if err := dec.Decode(&patch); err != nil {
							t.Fatal(err)
						}
						tags = patch.Tags
					default:
						t.Fatalf("unexpected %s", req.Method)
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(map[string]any{
						"id": "g1", "uid": heldUpdateUID, "state": "active", "ownerKind": "tenant", "tags": tags,
						"rules": map[string]any{"ingress": []any{}, "egress": []any{}},
					}); err != nil {
						t.Fatal(err)
					}
				}),
			}
			old := tfTags(map[string]string{"team": "old"})
			run := newProtocolRunWithProvider(t, "http://127.0.0.1", securityGroupResourceSuffix, map[string]tftypes.Value{
				"id": str("g1"), "region": str("test"), "project": str("test"), "state": str("active"),
				"tags": old, tagsAllAttribute: old,
			}, nil, p)
			var prior map[string]tftypes.Value
			if err := run.config.As(&prior); err != nil {
				t.Fatal(err)
			}
			next := tfTags(map[string]string{"team": "new"})
			planned := with(prior, map[string]tftypes.Value{"tags": next, tagsAllAttribute: next})
			private, err := json.Marshal(map[string][]byte{"uid": []byte(`"` + heldUpdateUID + `"`)})
			if err != nil {
				t.Fatal(err)
			}
			got := run.apply(t.Context(), run.config, protoPlan{state: tftypes.NewValue(run.obj, planned), private: private})
			if errs := diagnosticErrors(got.diags); len(errs) > 0 {
				t.Fatal(errs)
			}
			if patch.Tags["team"] != "new" || patch.Tags["external"] != tc.value {
				t.Errorf("PATCH tags = %v, want team=new and external=%v (%T)", patch.Tags, tc.value, tc.value)
			}
		})
	}
}
