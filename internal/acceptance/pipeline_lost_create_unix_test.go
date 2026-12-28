//go:build unix

package acceptance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPipelineLostCreateRefusesUnconfirmedOwnership(t *testing.T) {
	t.Parallel()
	const heldUID, token = "uid-a", "our-token"
	for _, tc := range []struct {
		name, uid, token, reason string
		deletes                  int32
	}{
		{"reused name", "uid-b", token, "want held UID", 0},
		{"changed token", heldUID, "another-token", "different create token", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := clusterCollection + "/fixture"
			var deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != path {
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch req.Method {
				case http.MethodGet:
					if deletes.Load() != 0 {
						answerCluster(t, w, "", "")
						return
					}
					row := pipelineCluster{UID: tc.uid, State: "active", Tags: map[string]string{createTokenKey: tc.token}}
					if err := json.NewEncoder(w).Encode(row); err != nil {
						t.Error(err)
					}
				case http.MethodDelete:
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			p := newPipelineDeletionFixture(t, server)
			p.path, p.token = path, token
			p.owned = make(map[string]bool)
			p.deleteInterval = time.Millisecond

			if err := p.claimHeldCreate(heldUID); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("claiming the held create returned %v, want %q", err, tc.reason)
			}
			if len(p.owned) != 0 {
				t.Errorf("claiming the held create recorded ownership: %v", p.owned)
			}
			p.cleanup()
			if got := deletes.Load(); got != tc.deletes {
				t.Errorf("cleanup sent %d DELETE requests, want %d", got, tc.deletes)
			}
		})
	}
}
