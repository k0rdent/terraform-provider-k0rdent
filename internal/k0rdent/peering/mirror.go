package peering

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

// Mirror is the identity and state of a peering that points back at the local
// VPC. A row without an ID or state leaves the matching field at its zero
// value.
type Mirror struct {
	ID    string
	State k0rdent.VPCPeeringState
}

// Active reports whether the mirrored peering is in the active state.
func (m Mirror) Active() bool {
	return m.State == k0rdent.VPCPeeringStateActive
}

// FindMirror finds an active peering that points back to the local VPC. When
// no match is active, it returns the first match in the server's order.
func FindMirror(rows []k0rdent.VPCPeering, pointsBack func(string) bool) (Mirror, bool) {
	var first Mirror
	var found bool
	for _, row := range rows {
		if row.RemoteVpc == nil || !pointsBack(*row.RemoteVpc) {
			continue
		}
		var match Mirror
		if row.Id != nil {
			match.ID = *row.Id
		}
		if row.State != nil {
			match.State = *row.State
		}
		if match.Active() {
			return match, true
		}
		if !found {
			first, found = match, true
		}
	}
	return first, found
}
