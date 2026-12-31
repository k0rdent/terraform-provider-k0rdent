package fake

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkloadPeeringProbeNeedsBothSidesAndTheHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		back   bool
		target string
		want   string
	}{
		{"traffic in both directions", true, "10.80.11.1", "Succeeded"},
		{"one active side", false, "10.80.11.1", "Failed"},
		{"wrong host", true, "10.80.11.2", "Failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newState()
			o := newObjects(scope{region: "r", project: "p"})
			s.scopes[o.scope] = o
			c := &cluster{id: "c", uid: "cluster"}
			o.clusters[at{id: c.id}] = c
			g := &instanceGroup{id: "g", uid: "group", held: map[string]int32{"worker": 1}}
			o.groups[at{id: g.id}] = g
			o.vpcs[at{id: "vpc-c"}] = &fakeVPC{ownerKind: "cluster", ownerUID: c.uid}
			o.vpcs[at{id: "vpc-g"}] = &fakeVPC{ownerKind: "instance_group", owner: g.id, ownerUID: g.uid}
			base := "/v1/regions/r/projects/p/networking/vpcs/"
			o.peerings[at{"vpc-c", "out"}] = &fakePeering{vpc: "vpc-c", remoteVPC: base + "vpc-g", state: "active"}
			if tc.back {
				o.peerings[at{"vpc-g", "back"}] = &fakePeering{vpc: "vpc-g", remoteVPC: base + "vpc-c", state: "active"}
			}
			pod := `{"metadata":{"name":"release-peering-probe"},"spec":{"hostNetwork":true,"containers":[{"command":["sh","-c","probe","ssh-probe","` + tc.target + `"]}]}}`
			send := func(method, path, body string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				s.servePeeringProbe(w, httptest.NewRequest(method, path, strings.NewReader(body)), c)
				return w
			}
			if w := send(http.MethodPost, probePodsPath, pod); w.Code != http.StatusCreated {
				t.Fatalf("create got %d: %s", w.Code, w.Body)
			}
			if w := send(http.MethodGet, probePodPath, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("want %s, got %d: %s", tc.want, w.Code, w.Body)
			}
			if w := send(http.MethodDelete, probePodPath, ""); w.Code != http.StatusOK {
				t.Fatalf("delete got %d: %s", w.Code, w.Body)
			}
			if w := send(http.MethodGet, probePodPath, ""); w.Code != http.StatusNotFound {
				t.Fatalf("after delete got %d: %s", w.Code, w.Body)
			}
		})
	}
}
