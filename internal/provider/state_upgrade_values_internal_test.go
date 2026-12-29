package provider

import (
	"bytes"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func attributesOf(t *testing.T, value tftypes.Value) map[string]tftypes.Value {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := value.As(&attrs); err != nil {
		t.Fatal(err)
	}
	return attrs
}

// TestAnUpgradeStartsTagsAllAsTheTags checks that upgrades from versions
// predating `tags_all` initialize it with the tags in state.
func TestAnUpgradeStartsTagsAllAsTheTags(t *testing.T) {
	t.Parallel()
	server := protocolServer(t)
	for suffix, addedBy := range map[string]int64{
		clusterResourceSuffix: 4, networkResourceSuffix: 1, securityGroupResourceSuffix: 1, vpcPeeringResourceSuffix: 1,
	} {
		for version := range addedBy + 1 {
			for name, tags := range map[string]any{"tags": map[string]any{"team": "ml"}, "no tags": nil} {
				raw, err := json.Marshal(map[string]any{"id": "x", "tags": tags})
				if err != nil {
					t.Fatal(err)
				}
				got, diags := upgradeThroughProtocol(t, server, ResourceName(suffix), version, raw)
				if errs := diagnosticErrors(diags); len(errs) != 0 {
					t.Errorf("%s from version %d with %s: %v", suffix, version, name, errs)
					continue
				}
				want := map[string]tftypes.Value{}
				if tags != nil {
					want["team"] = str("ml")
				}
				if all := attributesOf(t, got)["tags_all"]; !all.Equal(tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, want)) {
					t.Errorf("%s from version %d with %s: tags_all = %v, want %v", suffix, version, name, all, want)
				}
			}
		}
	}
}

func TestAnUpgradeKeepsALargeNumberExact(t *testing.T) {
	t.Parallel()
	const ceiling = "9007199254740993" // First positive integer float64 can't store exactly.
	got, diags := upgradeThroughProtocol(t, protocolServer(t), ResourceName(clusterResourceSuffix), 3,
		[]byte(`{"id":"x","storage_ceiling_gib":`+ceiling+`}`))
	if errs := diagnosticErrors(diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	var kept *big.Float
	if err := attributesOf(t, got)["storage_ceiling_gib"].As(&kept); err != nil || kept == nil {
		t.Fatalf("storage_ceiling_gib = %v, %v", kept, err)
	}
	if text := kept.Text('f', 0); text != ceiling {
		t.Errorf("storage_ceiling_gib = %s, want %s", text, ceiling)
	}
}

// The private state holds the UID that proves the object is the same one.
func TestAMovedBlockKeepsPrivateStateAndRefusesNewerState(t *testing.T) {
	t.Parallel()
	server := protocolServer(t)
	typeName := ResourceName(clusterResourceSuffix)
	_, current := currentStateType(t, server, typeName)
	private := []byte(`{"platform_uid":"ImhlbGQi"}`) // The base64 of "held" as JSON.
	for version, refused := range map[int64]bool{0: false, current: false, current + 1: true} {
		resp, err := server.MoveResourceState(t.Context(), &tfprotov6.MoveResourceStateRequest{
			SourceProviderAddress: preReleaseAddress, SourceTypeName: preReleaseProviderTypeName + "_" + clusterResourceSuffix,
			SourceSchemaVersion: version, SourceState: &tfprotov6.RawState{JSON: []byte(`{"id":"x"}`)},
			SourcePrivate: private, TargetTypeName: typeName,
		})
		if err != nil {
			t.Fatal(err)
		}
		errs := strings.Join(diagnosticErrors(resp.Diagnostics), "\n")
		if refused != strings.Contains(errs, "A newer build of the provider wrote it") || !refused && errs != "" {
			t.Errorf("a move from version %d: %q, want refused %t", version, errs, refused)
		}
		if !refused && !bytes.Equal(resp.TargetPrivate, private) {
			t.Errorf("a move from version %d left private state %q, want %q", version, resp.TargetPrivate, private)
		}
	}
}
