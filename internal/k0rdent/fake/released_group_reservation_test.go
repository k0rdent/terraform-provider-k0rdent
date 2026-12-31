package fake

import "testing"

func TestFailedGroupKeepsItsReleasedReservationID(t *testing.T) {
	reads := failedFiredGroup(t, newState())
	const pool = "gpu-workers"
	first := poolsOf(t, reads[0])[pool]
	id, ok := first["reservationId"].(string)
	if !ok || id == "" {
		t.Fatalf("the pool did not report its reservation: %v", first)
	}
	final := reads[len(reads)-1]
	if final["state"] != "failed" {
		t.Fatalf("group state = %v, want failed", final["state"])
	}
	released := poolsOf(t, final)[pool]
	if released["reservationId"] != id {
		t.Errorf("released pool reservationId = %v, want %s", released["reservationId"], id)
	}
}
