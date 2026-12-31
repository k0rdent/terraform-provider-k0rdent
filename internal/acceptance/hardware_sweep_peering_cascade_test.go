package acceptance

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepLeavesOwnersOfUnrecordedPeerings(t *testing.T) {
	for _, kind := range []string{"cluster", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv(realapi.HardwareSweepSnapshot, "")
			target := sweepTarget(t, kind)
			const vpc = sweepWireProject + "/networking/vpcs"
			const peering = "another-run-peering"
			owner := "cluster"
			if kind == "instance group" {
				owner = "instance_group"
			}
			path, requests := finalSweepFixture(t, map[string][]finalSweepReply{
				target.path: {{http.StatusOK, fmt.Sprintf(`{"state":"active","uid":%q}`, sweptUID)}},
				vpc:         {{http.StatusOK, fmt.Sprintf(`{"vpcs":[{"id":"owned-vpc","ownerId":%q,"ownerKind":%q}]}`, sweptUID, owner)}},
				vpc + "/owned-vpc/peerings": {
					{http.StatusOK, `{"peerings":[],"nextPageToken":"next"}`},
					{http.StatusOK, fmt.Sprintf(`{"peerings":[{"id":%q,"uid":%q}]}`, peering, foreignUID)},
				},
			}, target.path)
			recordFinalSweepObjects(t, path, realapi.SweepObject{Kind: kind, ID: sweptID, Region: sweptRegion, Project: sweptProject})
			err := runSweepers(sweptRegion)
			checkSweepError(t, err, peering)
			for _, req := range requests() {
				if req.method == http.MethodDelete {
					t.Errorf("sweep sent DELETE %s, which would remove %s", req.path, peering)
				}
			}
		})
	}
}
