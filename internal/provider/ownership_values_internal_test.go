package provider

import (
	"encoding/json"
	"maps"

	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

func TestCreateOwnershipValues(t *testing.T) {
	t.Parallel()
	const createHash = "8956436d14158bf2ffda5916927271fd9733f675825b28a9bac610c28d3e4bf6"
	const receiptHash = "89985691f87f72dff8688521cd319cfb4c885b36e9ed64ebc72fa2164894bfbc"
	for _, tc := range []struct {
		name, token, receipt string
		want                 tagProof
	}{
		{"unmarked", "", "", tagProof{}},
		{"token only", "sample-create", "", tagProof{Token: createHash}},
		{"receipt only", "", "sample-receipt", tagProof{Receipt: receiptHash}},
		{"both", "sample-create", "sample-receipt", tagProof{Token: createHash, Receipt: receiptHash}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			private := memPrivate{}
			var ds diag.Diagnostics
			pinCreate(t.Context(), private, "group-uid", tc.token, tc.receipt, &ds)
			if ds.HasError() {
				t.Fatal(ds)
			}
			var saved map[string]string
			if err := json.Unmarshal(private["ownership_digests"], &saved); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(saved, map[string]string{"Token": tc.want.Token, "Receipt": tc.want.Receipt}) {
				t.Errorf("stored ownership fields = %v, want %+v", saved, tc.want)
			}
			checkPinnedOwnership(t, private, tc.want)
		})
	}
}

func checkPinnedOwnership(t *testing.T, private memPrivate, initial tagProof) {
	t.Helper()
	pin := heldPin(t.Context(), private, clusterTarget{}, "group", "")
	if pin.uid != "group-uid" || pin.learnToken {
		t.Fatal("lost the recorded UID or treated this group as a legacy import")
	}
	if err := pin.matchTags(initial); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []tagProof{{Token: "other", Receipt: initial.Receipt}, {Token: initial.Token, Receipt: "other"}} {
		if pin.matchTags(changed) == nil {
			t.Error("accepted changed ownership")
		}
	}
}
