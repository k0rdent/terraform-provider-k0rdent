package kindtarget

import "testing"

func TestIsLocalPipeline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		endpoint, kubeContext string
		want                  bool
	}{
		{"http://localhost:14000", "kind-test", true},
		{"http://127.0.0.1:14000", "kind-test", true},
		{"http://[::1]:14000", "kind-test", true},
		{"https://hardware.invalid:14000", "kind-test", false},
		{"http://localhost.hardware.invalid:14000", "kind-test", false},
		{"http://localhost:14000", "hardware", false},
		{"http://localhost:14000", "", false},
		{"http://local@localhost:14000", "kind-test", false},
		{"http://localhost", "kind-test", false},
		{"http://[", "kind-test", false},
	} {
		if got := IsLocalPipeline(tc.endpoint, tc.kubeContext); got != tc.want {
			t.Errorf("IsLocalPipeline(%q, %q) = %t, want %t", tc.endpoint, tc.kubeContext, got, tc.want)
		}
	}
}
