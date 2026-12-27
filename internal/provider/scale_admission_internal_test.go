package provider

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestScaleGateWaitsForSettlement(t *testing.T) {
	for _, uid := range []string{heldUpdateUID, identityOther} {
		t.Run(uid, func(t *testing.T) {
			checkScaleGate(t, uid)
		})
	}
}

func checkScaleGate(t *testing.T, uid string) {
	posts, reads := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		live, state := heldUpdateUID, "active"
		if r.Method == http.MethodPost {
			posts++
			if posts == 1 {
				refuse(t, w, settlingBody)
				return
			}
		} else if posts > 0 {
			reads++
			if reads <= 4 {
				state = "updating"
			} else {
				live = uid
			}
		}
		writeJSON(w, map[string]any{"id": "g1", "uid": live, "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": state})
	}))
	t.Cleanup(server.Close)
	diags := scaleGroup(t, server, time.Second)
	wantPosts := 1
	if uid == heldUpdateUID {
		wantPosts = 2
	}
	if diags.HasError() != (uid != heldUpdateUID) || posts != wantPosts || reads < 5 {
		t.Fatalf("posts=%d reads=%d %s", posts, reads, diagText(diags))
	}
}
