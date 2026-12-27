package securitygroup

import (
	"encoding/json"
	"testing"
)

func TestAttachmentsDistinguishAnEmptyListFromAMissingObservation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		invalid  bool
		onlyVPCs bool
		failed   bool
	}{
		{name: "absent", body: `{}`, invalid: true},
		{name: "null", body: `{"attachments":null}`, invalid: true},
		{name: "empty", body: `{"attachments":[]}`, onlyVPCs: true},
		{name: "known VPC", body: `{"attachments":[{"kind":"vpc","id":"left","state":"active"}]}`, onlyVPCs: true},
		{name: "another VPC", body: `{"attachments":[{"kind":"vpc","id":"other","state":"failed"}]}`, failed: true},
		{name: "same name in another collection", body: `{"attachments":[{"kind":"cluster","id":"left","state":"active"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got Attachments
			err := json.Unmarshal([]byte(tc.body), &got)
			if (err != nil) != tc.invalid {
				t.Fatalf("decode = %v, want invalid %v", err, tc.invalid)
			}
			if got.HeldOnlyByVPCs([]string{"left"}) != tc.onlyVPCs || got.HasFailedHolder() != tc.failed {
				t.Errorf("attachments = %+v, want only a known VPC or empty %v and failed holder %v", got, tc.onlyVPCs, tc.failed)
			}
			if got.HeldOnlyByVPCs(nil) {
				t.Fatal("accepted the observation without any VPCs to check")
			}
		})
	}
}
