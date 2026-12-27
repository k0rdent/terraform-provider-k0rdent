package peering_test

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/peering"
)

func TestFindMirrorPrefersTheActiveMatch(t *testing.T) {
	const local = "/v1/regions/r/projects/p/networking/vpcs/local"
	rows := []k0rdent.VPCPeering{
		{RemoteVpc: new("other"), State: new(k0rdent.VPCPeeringStateActive)},
		{},
		{RemoteVpc: new(local), Id: new("first"), State: new(k0rdent.VPCPeeringStateDeleting)},
		{RemoteVpc: new(local), Id: new("second"), State: new(k0rdent.VPCPeeringStateCreating)},
		{RemoteVpc: new(local), Id: new("active"), State: new(k0rdent.VPCPeeringStateActive)},
	}
	match := func(ref string) bool { return ref == local }
	active, found := peering.FindMirror(rows, match)
	if !found || active.ID != "active" || !active.Active() {
		t.Fatalf("active mirror = %+v, found %v", active, found)
	}
	first, found := peering.FindMirror(rows[:4], match)
	if !found || first.ID != "first" || first.State != k0rdent.VPCPeeringStateDeleting || first.Active() {
		t.Fatalf("first pending mirror = %+v, found %v", first, found)
	}
	if absent, found := peering.FindMirror(rows[:2], match); found || absent.Active() || absent.ID != "" {
		t.Fatalf("absent mirror = %+v, found %v", absent, found)
	}
	incomplete, found := peering.FindMirror([]k0rdent.VPCPeering{{RemoteVpc: new(local)}}, match)
	if !found || incomplete.ID != "" || incomplete.State != "" || incomplete.Active() {
		t.Fatalf("mirror with omitted state = %+v, found %v", incomplete, found)
	}
}
