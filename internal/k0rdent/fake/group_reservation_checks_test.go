package fake

import "testing"

func TestGroupReservationCheckRequiresAnActiveGroupAndItsHosts(t *testing.T) {
	const id = "reservation"
	pool := map[string]any{"nodePool": "workers", "reservationId": id}
	active := map[string]any{"state": "active", "nodePools": []any{pool}}
	failed := map[string]any{"state": "failed", "nodePools": []any{pool}}
	host := map[string]any{"instanceGroupId": "x", "nodePool": "workers", "reservationUuid": id}
	other := map[string]any{"instanceGroupId": "another", "nodePool": "workers", "reservationUuid": id}
	for _, tc := range []struct {
		name  string
		final map[string]any
		hosts []any
	}{
		{"still creating", nil, []any{host, host}},
		{"failed", failed, []any{host, host}},
		{"no hosts", active, nil},
		{"only one host of the group", active, []any{host, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkGroupReservation(t, "x", tc.final, tc.hosts, id); err == nil {
				t.Error("the reservation check accepted this result")
			}
		})
	}
}
