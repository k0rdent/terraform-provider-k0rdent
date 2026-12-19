package acceptance

import "testing"

func TestLifecycleTraceKeepsOperationIdentityAcrossRetries(t *testing.T) {
	t.Parallel()
	tr := lifecycleTrace{names: map[string]string{}, count: map[string]int{}}
	const first = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const second = "BCDEFGHIJKLMNOPQRSTUVWXYZ2"
	for _, tc := range []struct{ raw, want string }{
		{"Operation id: " + first + " (attempt 1)", "Operation id: <operation-1> (attempt 1)"},
		{"Operation id: " + second + " (attempt 1)", "Operation id: <operation-2> (attempt 1)"},
		{"Operation id: " + first + " (attempt 2)", "Operation id: <operation-1> (attempt 2)"},
		{"Operation id: unavailable", "Operation id: unavailable"},
		{"Operation id: " + first + "X", "Operation id: " + first + "X"},
		{"cluster: " + first, "cluster: " + first},
	} {
		if got := tr.normalize(tc.raw); got != tc.want {
			t.Errorf("normalized %q to %q, want %q", tc.raw, got, tc.want)
		}
	}
}
