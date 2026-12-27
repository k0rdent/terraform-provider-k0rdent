package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Another writer changes the description between a successful write and GET.
// The next refresh must expose the change.
func TestConcurrentDescription(t *testing.T) {
	for kind := range resumableKinds {
		for _, op := range []string{"create", "update"} {
			if op == "update" && (kind == "subnet" || kind == "VPC peering") {
				continue
			}
			t.Run(kind+"/"+op, func(t *testing.T) {
				p, r := resumableRun(t, kind)
				p.createState = settledState
				prior := tftypes.NewValue(r.obj, nil)
				var private []byte
				method := http.MethodPost
				if op == "update" {
					made := r.apply(t.Context(), prior, r.plan(prior, nil))
					if errs := diagnosticErrors(made.diags); len(errs) > 0 {
						t.Fatal(errs)
					}
					prior, private = r.read(made.state, made.private)
					method = http.MethodPatch
				}
				r.config = withValues(t, r.config, map[string]tftypes.Value{nameDescription: str("planned")})
				plan := r.plan(prior, private)
				p.setAnswer(func(req *http.Request, body map[string]any) {
					if req.Method == method {
						body["description"] = "planned"
						p.setField("description", "outside")
					}
				})
				got := r.apply(t.Context(), prior, plan)
				if errs := diagnosticErrors(got.diags); len(errs) > 0 || p.sent(method, "") != 1 {
					t.Fatalf("write %s: %v", method, errs)
				}
				conforms(t, plan.state, got.state)
				fresh, _ := r.read(got.state, got.private)
				if !recoveryValue(t, fresh, nameDescription).Equal(str("outside")) {
					t.Error("refresh lost external description")
				}
			})
		}
	}
}

func TestConcurrentScaleDuringMetadataUpdate(t *testing.T) {
	for _, kind := range []string{"cluster", "instance group", "network"} {
		t.Run(kind, func(t *testing.T) {
			p, r := resumableRun(t, kind)
			p.createState = settledState
			if kind == "cluster" {
				p.body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 2}}
				p.body["nodeCount"] = 2
			}
			null := tftypes.NewValue(r.obj, nil)
			made := r.apply(t.Context(), null, r.plan(null, nil))
			if errs := diagnosticErrors(made.diags); len(errs) > 0 {
				t.Fatal(errs)
			}
			prior, private := r.read(made.state, made.private)
			r.config = withValues(t, r.config, map[string]tftypes.Value{nameDescription: str("edited")})
			plan := r.plan(prior, private)
			events := p.sent(http.MethodGet, "/runtime/events")
			p.setAnswer(func(req *http.Request, body map[string]any) {
				if req.Method == http.MethodPatch {
					body["state"], body["description"] = updatingState, "edited"
					p.set(updatingState)
					p.setField("description", "edited")
					if kind == "cluster" {
						p.setField("nodePools", []any{map[string]any{"id": "workers", "nodeCount": 3}})
						p.setField("nodeCount", 3)
					}
				}
			})
			got := r.apply(t.Context(), prior, plan)
			if errs := diagnosticErrors(got.diags); len(errs) > 0 || p.sent("PATCH", "") != 1 {
				t.Fatalf("metadata edit: %v", errs)
			}
			conforms(t, plan.state, got.state)
			p.settle()
			if kind == "cluster" {
				if polls := p.sent(http.MethodGet, "/runtime/events") - events; polls != 1 {
					t.Fatalf("followed events %d times, want one poll", polls)
				}
				if p.sent(http.MethodPost, "/scale") != 0 {
					t.Fatal("metadata edit sent a scale")
				}
				fresh, _ := r.read(got.state, got.private)
				if !recoveryValue(t, fresh, nameNodeCount).Equal(tftypes.NewValue(tftypes.Number, 3)) {
					t.Fatal("refresh missed resize")
				}
			}
		})
	}
}
