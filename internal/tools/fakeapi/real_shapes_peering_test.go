package main

import (
	"net/http"
	"testing"
	"time"
)

func TestPeeringCreateAndReadMatchTheKindShape(t *testing.T) {
	s := newState()
	clusterInP(t, s)
	path := map[string]string{"vpcId": "vpc-c", "id": "to-q"}
	const local = "/v1/regions/r/projects/p/networking/vpcs/vpc-c"
	const remote = "/v1/regions/r/projects/q/networking/vpcs/vpc-c"
	code, created := in(t, s.createVPCPeering, http.MethodPost, "r", "p", path,
		`{"id":"to-q","remoteVpc":"`+remote+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, created)
	}
	code, read := in(t, s.getVPCPeering, http.MethodGet, "r", "p", path, "")
	if code != http.StatusOK {
		t.Fatalf("read: %d %v", code, read)
	}
	if uid, ok := created["uid"].(string); !ok || uid == "" || read["uid"] != uid {
		t.Errorf("uid = %v on create and %v on read, want one stable uid", created["uid"], read["uid"])
	}
	for phase, row := range map[string]map[string]any{"create": created, "read": read} {
		for name, value := range map[string]string{
			"localVpc": local, "remoteVpc": remote, "selfLink": local + "/peerings/to-q", "region": "r", "projectId": "p",
		} {
			if got := row[name]; got != value {
				t.Errorf("%s: %s = %v, want %q", phase, name, got, value)
			}
		}
		for _, name := range []string{"createdAt", "updatedAt"} {
			value, ok := row[name].(string)
			if _, err := time.Parse(time.RFC3339Nano, value); !ok || err != nil {
				t.Errorf("%s: %s = %v, want an RFC3339 timestamp", phase, name, row[name])
			}
		}
		for _, name := range []string{"systemTags", "tags"} {
			tags, ok := row[name].(map[string]any)
			if !ok || len(tags) != 0 {
				t.Errorf("%s: %s = %v, want an empty object", phase, name, row[name])
			}
		}
		for _, name := range []string{"displayName", "description"} {
			if got, present := row[name]; present {
				t.Errorf("%s: %s = %v, want omitted", phase, name, got)
			}
		}
	}

	code, named := in(t, s.createVPCPeering, http.MethodPost, "r", "p", path,
		`{"id":"named","remoteVpc":"`+remote+`","displayName":"Private routing","description":"Peer to Q","tags":{"team":"infra"}}`)
	if code != http.StatusCreated || named["displayName"] != "Private routing" || named["description"] != "Peer to Q" {
		t.Fatalf("named create: %d %v", code, named)
	}
	tags, ok := named["tags"].(map[string]any)
	if !ok || tags["team"] != "infra" {
		t.Errorf("named peering tags = %v, want team=infra", tags)
	}
}
