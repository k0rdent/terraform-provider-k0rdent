package realapi

import "testing"

func TestLiveCreateWorkers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, configured, apiVersion, want string
	}{
		{"affected empty pool", "0", "v1.3.1", "1"},
		{"affected default pool", "", "v1.3.1", "1"},
		{"unknown empty pool", "0", "", "1"},
		{"unaffected empty pool", "0", "v1.4.0", "0"},
		{"unaffected default pool", "", "v1.4.0", ""},
		{"positive on affected version", "2", "v1.3.1", "2"},
		{"positive on unknown version", "1", "", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := liveCreateWorkers(tc.configured, tc.apiVersion); got != tc.want {
				t.Fatalf("liveCreateWorkers(%q, %q) = %q, want %q", tc.configured, tc.apiVersion, got, tc.want)
			}
		})
	}
}
