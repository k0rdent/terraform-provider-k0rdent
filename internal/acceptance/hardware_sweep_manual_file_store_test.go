package acceptance

import (
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepAfterManualFileStoreRemoval(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	for _, tc := range []struct {
		name  string
		reply finalSweepReply
		want  string
	}{
		{"removed", finalSweepReply{http.StatusNotFound, sweepNotFound}, ""},
		{"present", finalSweepReply{http.StatusOK, `{"uid":"` + sweptUID + `","state":"active"}`}, "was there before"},
		{"gateway 404", finalSweepReply{http.StatusNotFound, `{"message":"no route"}`}, "was there before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := sweepTarget(t, "file store")
			path, requests := finalSweepFixture(t, map[string][]finalSweepReply{target.path: {tc.reply}})
			o := realapi.SweepObject{Kind: "file store", ID: sweptID, Region: sweptRegion, Project: sweptProject}
			recordFinalSweepObjects(t, path, o)
			if err := realapi.RecordSweepBefore(sweepFixtureBinding(path), o); err != nil {
				t.Fatal(err)
			}
			err := runSweepers(sweptRegion)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("sweep error %v, want %q", err, tc.want)
			}
			for _, r := range requests() {
				if r.method != http.MethodGet {
					t.Errorf("manual-removal check wrote to the platform: %+v", r)
				}
			}
		})
	}
}
