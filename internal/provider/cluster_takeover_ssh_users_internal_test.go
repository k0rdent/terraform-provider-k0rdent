package provider

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestClusterTakeoverNamesExistingSSHUsers(t *testing.T) {
	t.Parallel()
	for by, proof := range takeoverProofs(ownership.Cluster) {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			w := foundAgain(t, ownership.Cluster, proof, map[string]any{nameSSHAccess: []any{
				map[string]any{"username": "deploy", "ssh_public_keys": []any{keyA}},
				map[string]any{"username": "ops", "ssh_public_keys": []any{keyA}},
			}}, nil)
			out := w.apply()
			if out.failed() || out.row == nil || w.sent() != "" {
				t.Fatalf("takeover errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
			}
			for _, warnings := range [][]string{out.planWarns, out.applyWarn} {
				got := strings.Join(warnings, "\n")
				containsAll(t, "SSH warning", got, "ssh_access", `"deploy"`, `"ops"`)
				if strings.Contains(got, keyA) {
					t.Fatal("warning includes a public key")
				}
			}
			w.holds(w.uid)
			w.hasNothingToDo()
		})
	}
}
