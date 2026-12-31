package provider

import (
	"net/http"
	"strings"
	"testing"
)

func TestInstanceGroupReleaseRechecksHostAfterTheGroupRead(t *testing.T) {
	t.Parallel()
	for _, changeAt := range []string{resizeGroupPath, resizeGroupPath + "/scale"} {
		t.Run(changeAt, func(t *testing.T) {
			t.Parallel()
			r, plan := resizeCase{start: 3, goal: 2, release: []int{1}}.begin(t)
			f := r.platform
			var listed, changed, sent bool
			f.before = func(req *http.Request) {
				if listed && req.URL.Path == changeAt {
					f.hosts[1].state = "running"
					changed = true
				}
				listed = listed || req.URL.Path == resizeHostsPath
				sent = sent || req.Method == http.MethodPost
			}
			result := r.config.apply(t.Context(), r.current.state, plan)
			errs := diagnosticErrors(result.diags)
			if !changed || len(errs) == 0 || f.held("hosts") != 3 || len(f.admitted) != 0 {
				t.Fatalf("host changed: %t, hosts held: %d, admitted: %v, errors: %v", changed, f.held("hosts"), f.admitted, errs)
			}
			if changeAt == resizeGroupPath {
				if sent {
					t.Errorf("the provider sent a scale after the host became busy: %v", errs)
				}
			} else if !sent || !strings.Contains(strings.Join(errs, " "), "INSTANCES_NOT_DEPROVISIONED") {
				t.Errorf("expected the platform to refuse the scale at admission, sent: %t, errors: %v", sent, errs)
			}
			t.Logf("scale sent: %t, hosts held: %d, errors: %v", sent, f.held("hosts"), errs)
		})
	}
}
