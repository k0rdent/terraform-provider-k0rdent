package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestTwoRowsRefuseAnInstanceGroupReplacement(t *testing.T) {
	for _, order := range []string{"replacement first", "retained row first"} {
		for _, refresh := range []string{"no refresh", "refresh"} {
			t.Run(order+"/"+refresh, func(t *testing.T) {
				p, a, b, deletes := sharedInstanceGroup(t, refresh == "refresh")
				keep := p.config
				replace := withValues(t, keep.Copy(), map[string]tftypes.Value{"id": str("new-pig")})
				core := ownershipCore{t: t}
				var out coreRun
				var replacement change
				for i, row := range inOrder(order == "replacement first", a, b) {
					p.config = keep
					if row == a {
						p.config = replace
					}
					planned, ok := core.plan(p, row, &out)
					if !ok {
						if i == 0 {
							t.Fatalf("the first row was refused: %v", out.planErrs)
						}
						break
					}
					if row == a {
						if planned.action != coreReplace {
							t.Fatalf("row a planned %q, want replacement", planned.action)
						}
						replacement = planned
					}
				}
				if len(out.planErrs) == 0 {
					// Apply only the delete half of the accepted replacement.
					p.configure()
					out.row = a
					core.remove(t.Context(), p, replacement.plan.private, &out)
					t.Errorf("plan accepted row a's replacement beside row b. Delete diagnostics: %v", out.applyErrs)
				} else {
					containsAll(t, "the refusal", strings.Join(out.planErrs, "\n"),
						"Two addresses in state hold one object", "pig", identityHeld)
				}
				if *deletes != 0 {
					t.Errorf("sent %d DELETE requests, want none", *deletes)
				}
			})
		}
	}
}

func sharedInstanceGroup(t *testing.T, refresh bool) (*protocolRun, *coreRow, *coreRow, *int) {
	t.Helper()
	platform := newResizePlatform(t, 1)
	var deletes int
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete {
			deletes++
		}
		w := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/new-pig"):
			writeTestError(t, w, http.StatusNotFound, "not found")
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/compute/cluster-types/"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"status": "available", "nodePools": []any{map[string]any{"id": "hosts", "nodeCountDefault": 1}},
			})
		case req.Method == http.MethodGet && req.URL.Path == "/v1/regions/global/projects":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"projects": []any{map[string]any{"id": "test", "region": "test"}},
			})
		default:
			return platform.RoundTrip(req)
		}
		return w.Result(), nil
	})
	p := groupProtocol(t, wire, time.Second)(groupConfig{sizes: map[string]int{"hosts": 1}})
	p.config = withValues(t, p.config, map[string]tftypes.Value{
		allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true),
	})
	state, private := p.read(p.config, nil)
	p.config = withValues(t, p.config, map[string]tftypes.Value{
		"uid":                   tftypes.NewValue(tftypes.String, nil),
		"state":                 tftypes.NewValue(tftypes.String, nil),
		"self_link":             tftypes.NewValue(tftypes.String, nil),
		"cluster_type_resolved": tftypes.NewValue(tftypes.String, nil),
	})
	p.configure()
	a, b := &coreRow{value: state, private: private}, &coreRow{value: state, private: private}
	if refresh {
		a.value, a.private = p.read(a.value, a.private)
		b.value, b.private = p.read(b.value, b.private)
	}
	for _, row := range []*coreRow{a, b} {
		if rowText(t, row, "id") != "pig" || rowText(t, row, "uid") != identityHeld {
			t.Fatal("both rows must hold the original instance group")
		}
	}
	return p, a, b, &deletes
}
