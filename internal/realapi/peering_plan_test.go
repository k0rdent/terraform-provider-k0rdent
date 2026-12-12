package realapi

import (
	"strings"
	"testing"
)

func TestPeeringRefreshRejectsChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, plan, failure string }{
		{"empty", `{"format_version":"1.2"}`, ""},
		{"no-op resource", `{"format_version":"1.2","resource_changes":[{"address":"k0rdent_vpc_peering.test[0]","change":{"actions":["no-op"]}}]}`, ""},
		{"drift", `{"format_version":"1.2","resource_drift":[{"address":"k0rdent_vpc_peering.test[0]","change":{"actions":["delete"]}}]}`, "reported drift"},
		{"output", `{"format_version":"1.2","output_changes":{"vpc":{"actions":["update"]}}}`, "output changes"},
		{"deferred", `{"format_version":"1.2","deferred_changes":[{"reason":"instance_count_unknown"}]}`, "deferred actions"},
		{"action", `{"format_version":"1.2","resource_changes":[{"address":"k0rdent_vpc_peering.test[0]","change":{"actions":["update"]}}]}`, "planned a change to k0rdent_vpc_peering.test[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPeeringRefresh([]byte(tc.plan))
			if tc.failure == "" && err != nil {
				t.Fatal(err)
			}
			if tc.failure != "" && (err == nil || !strings.Contains(err.Error(), tc.failure)) {
				t.Fatalf("got %v, want %q", err, tc.failure)
			}
		})
	}
}
