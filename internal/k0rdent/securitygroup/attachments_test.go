package securitygroup

import (
	"encoding/json"
	"testing"
)

func TestAttachmentsDistinguishAnEmptyListFromAMissingObservation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		invalid bool
		leaving bool
		failed  bool
	}{
		{name: "absent", body: `{}`, invalid: true},
		{name: "null", body: `{"attachments":null}`, invalid: true},
		{name: "empty", body: `{"attachments":[]}`},
		{name: "known VPC", body: `{"attachments":[{"kind":"vpc","id":"left","state":"active"}]}`, leaving: true},
		{name: "another VPC", body: `{"attachments":[{"kind":"vpc","id":"other","state":"failed"}]}`, failed: true},
		{name: "same name in another collection", body: `{"attachments":[{"kind":"cluster","id":"left","state":"active"}]}`},
		{name: "a cluster that goes", body: `{"attachments":[{"kind":"cluster","id":"c","state":"deleting"}]}`, leaving: true},
		{name: "one stays", body: `{"attachments":[{"kind":"vpc","id":"left","state":"active"},{"kind":"cluster","id":"c","state":"deleting"},{"kind":"cluster","id":"d","state":"active"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got Attachments
			err := json.Unmarshal([]byte(tc.body), &got)
			if (err != nil) != tc.invalid {
				t.Fatalf("decode = %v, want invalid %v", err, tc.invalid)
			}
			if got.Leaving([]string{"left"}) != tc.leaving || got.HasFailedHolder() != tc.failed {
				t.Errorf("attachments = %+v, want every holder leaving %v and failed holder %v", got, tc.leaving, tc.failed)
			}
		})
	}
}
