package provider

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// firstReleaseAttributes is what the v0.1.0 build saved for each kind.
var firstReleaseAttributes = map[string]string{
	"file_store":          "allow_replace capacity_gib consumer_status consumers description display_name etag export_locations id preferred_export_location project region self_link share_type state timeouts",
	"instance_group":      "allow_replace cluster_type cluster_type_resolved description display_name id node_pool project region self_link ssh_access ssh_public_keys_wo state timeouts vpc",
	"kubernetes_cluster":  "allow_replace cluster_type cluster_type_resolved description display_name id kubernetes_version node_count node_pool on_destroy_busy on_failed project region security_groups self_link ssh_access ssh_public_keys_wo state storage_ceiling_gib tags tags_all timeouts vpc",
	"network":             "allow_replace cluster_id description display_name evpn id infiniband nvlink project region self_link state tags tags_all timeouts type vpc",
	"project":             "allow_replace description display_name id organization_id region self_link status timeouts",
	"security_group":      "description display_name egress id ingress owner_kind project region rule_count self_link state tags tags_all timeouts",
	"subnet":              "address_pool allocate_gateway allow_replace cidr cluster_id description display_name exclude_ranges gateway id ip_version network prefix_length project region self_link state timeouts",
	"vpc_peering":         "description display_name id local_vpc project region remote_vpc self_link state tags tags_all timeouts vpc",
	"vpc_security_groups": "attached project region security_groups state timeouts vpc",
}

func managedSchemas(t *testing.T) map[string]schema.Schema {
	t.Helper()
	out := map[string]schema.Schema{}
	for _, build := range (&aiProvider{}).Resources(t.Context()) {
		r := build()
		var meta resource.MetadataResponse
		r.Metadata(t.Context(), resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &meta)
		var got resource.SchemaResponse
		r.Schema(t.Context(), resource.SchemaRequest{}, &got)
		out[strings.TrimPrefix(meta.TypeName, ResourcePrefix())] = got.Schema
	}
	return out
}

// TestLegacyRowHasNoValueThisVersionAdded checks that a value in any attribute
// introduced after v0.1.0 rules out a v0.1.0 row.
func TestLegacyRowHasNoValueThisVersionAdded(t *testing.T) {
	schemas := managedSchemas(t)
	if len(firstReleaseAttributes) != len(legacyFixed) {
		t.Fatalf("%d kinds recorded, %d recovered", len(firstReleaseAttributes), len(legacyFixed))
	}
	for suffix, list := range firstReleaseAttributes {
		old, row := strings.Fields(list), legacyRow{suffix: suffix, values: rowValues{}}
		for name := range schemas[suffix].Attributes {
			row.values[name] = tftypes.NewValue(tftypes.String, nil)
			if slices.Contains(old, name) {
				row.values[name] = str("x")
			}
		}
		if !row.lost(t.Context(), nil) {
			t.Errorf("%s: the row v0.1.0 left isn't recognised", suffix)
		}
		for name := range schemas[suffix].Attributes {
			if slices.Contains(old, name) {
				continue
			}
			row.values[name] = str("x")
			if row.lost(t.Context(), nil) {
				t.Errorf("%s: a row with a value for %s passes for v0.1.0's", suffix, name)
			}
			row.values[name] = tftypes.NewValue(tftypes.String, nil)
		}
	}
}

func TestLegacyRowPrivateDataOfThisVersion(t *testing.T) {
	row := legacyRow{suffix: networkResourceSuffix, values: rowValues{"id": str("n")}}
	for _, key := range []string{importingKey.name, createdWithoutUIDKey.name} {
		private, err := setPrivateKey(nil, key)
		if err != nil {
			t.Fatal(err)
		}
		if row.lost(t.Context(), private) {
			t.Errorf("a row with %s passes for v0.1.0's", key)
		}
	}
	if row.lost(t.Context(), legacyUID(t, "u")) {
		t.Error("a healthy row passes for one without a UID")
	}
}

// uncompared names the replacement rules legacyFixed leaves out, and why.
var uncompared = map[string]string{
	"allow_replace": "a provider setting", "create_token": "v0.1.0 had none", "id": "the row's key", "region": "the row's key", "project": "the row's key",
	"kubernetes_cluster.cluster_type": "cluster_type_resolved holds the platform's spelling",
	"instance_group.cluster_type":     "cluster_type_resolved holds the platform's spelling",
	"vpc_peering.tags":                "tags_all holds what the platform reports",
	"vpc_security_groups.vpc":         "the row's key",
}

func TestLegacyFixedCoversReplacements(t *testing.T) {
	for suffix, s := range managedSchemas(t) {
		fixed, recovers := legacyFixed[suffix]
		if !recovers {
			continue
		}
		for name := range fixed {
			if s.Attributes[name] == nil {
				t.Errorf("%s has no attribute %s", suffix, name)
			}
		}
		for _, name := range ReplacingAttributes(s) {
			name, _, _ = strings.Cut(name, ".")
			if fixed[name] != nil || uncompared[name] != "" || uncompared[suffix+"."+name] != "" {
				continue
			}
			t.Errorf("%s.%s can't change in place, and legacyFixed doesn't compare it", suffix, name)
		}
	}
}

type rowValues = map[string]tftypes.Value

func pools(names ...string) tftypes.Value {
	of := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	values := rowValues{}
	for _, name := range names {
		values[name] = tftypes.NewValue(of, rowValues{"size": tftypes.NewValue(tftypes.Number, 1)})
	}
	return tftypes.NewValue(tftypes.Map{ElementType: of}, values)
}

// objects builds a list of objects from pairs of attribute name and text.
func objects(rows ...rowValues) tftypes.Value {
	types := map[string]tftypes.Type{}
	for _, row := range rows {
		for name := range row {
			types[name] = tftypes.String
		}
	}
	of := tftypes.Object{AttributeTypes: types}
	values := make([]tftypes.Value, 0, len(rows))
	for _, row := range rows {
		values = append(values, tftypes.NewValue(of, row))
	}
	return tftypes.NewValue(tftypes.List{ElementType: of}, values)
}

func export(server, at string) rowValues { return rowValues{"server": str(server), "path": str(at)} }

func TestLegacyRowContradiction(t *testing.T) {
	const old, version = "0123456789abcdef0123456789abcdef", "/v1/regions/r/compute/cluster-types/gpu/versions/"
	number := func(n int) tftypes.Value { return tftypes.NewValue(tftypes.Number, n) }
	null := tftypes.NewValue(tftypes.String, nil)
	tagged := func(name, value string) wireOwner { return wireOwner{ID: "x", Tags: map[string]any{name: value}} }
	plain := wireOwner{ID: "x"}
	for _, tc := range []struct {
		name, suffix string
		prior, live  rowValues
		wire         wireOwner
		want         string
	}{
		{"same", clusterResourceSuffix, nil, nil, tagged(createTokenTag(), old), ""},
		{"no token", clusterResourceSuffix, nil, nil, plain, ""},
		{"no UID", networkResourceSuffix, nil, rowValues{"uid": null}, plain, "no UID"},
		{"another ID", networkResourceSuffix, nil, nil, wireOwner{ID: "y"}, "confirm its ID"},
		{"a token of this version", networkResourceSuffix, nil, nil, tagged(createTokenTag(), randomTokenPrefix+old), "create token"},
		{"a configured token", securityGroupResourceSuffix, nil, nil, tagged(createTokenTag(), "theirs"), "create token"},
		{"being created", fileStoreResourceSuffix, rowValues{"state": str("active")}, nil, wireOwner{ID: "x", State: "creating"}, "still being created"},
		{"a create that hadn't settled", networkResourceSuffix, rowValues{"state": str("creating")}, nil, wireOwner{ID: "x", State: "creating"}, ""},
		{"an upgrade", clusterResourceSuffix, rowValues{nameClusterTypeResolved: str(version + "1")}, rowValues{nameClusterTypeResolved: str(version + "2")}, plain, ""},
		{"another type", clusterResourceSuffix, rowValues{nameClusterTypeResolved: str(version + "1")}, rowValues{nameClusterTypeResolved: str("/v1/regions/r/compute/cluster-types/cpu/versions/1")}, plain, nameClusterTypeResolved},
		{"another VPC", clusterResourceSuffix, rowValues{"vpc": str("a")}, rowValues{"vpc": str("b")}, plain, "`vpc`"},
		{"no VPC now", clusterResourceSuffix, rowValues{"vpc": str("a")}, rowValues{"vpc": null}, plain, "`vpc`"},
		{"no VPC recorded", clusterResourceSuffix, rowValues{"vpc": null}, rowValues{"vpc": str("b")}, plain, ""},
		{"a raised ceiling", clusterResourceSuffix, rowValues{nameStorageCeiling: number(1)}, rowValues{nameStorageCeiling: number(2)}, plain, ""},
		{"a lower ceiling", clusterResourceSuffix, rowValues{nameStorageCeiling: number(2)}, rowValues{nameStorageCeiling: number(1)}, plain, nameStorageCeiling},
		{"other users", clusterResourceSuffix, rowValues{nameSSHAccess: objects(rowValues{"username": str("a")})}, rowValues{nameSSHAccess: objects(rowValues{"username": str("b")})}, plain, nameSSHAccess},
		{"a group's other version", instanceGroupResourceSuffix, rowValues{nameClusterTypeResolved: str(version + "1")}, rowValues{nameClusterTypeResolved: str(version + "2")}, plain, nameClusterTypeResolved},
		{"a group's version spelled as a URL", instanceGroupResourceSuffix, rowValues{nameClusterTypeResolved: str(version + "1")}, rowValues{nameClusterTypeResolved: str("https://api.example.com" + version + "1")}, plain, ""},
		{"other pools", instanceGroupResourceSuffix, rowValues{nameNodePool: pools("a")}, rowValues{nameNodePool: pools("a", "b")}, plain, nameNodePool},
		{"the same pools", instanceGroupResourceSuffix, rowValues{nameNodePool: pools("a")}, rowValues{nameNodePool: pools("a")}, plain, ""},
		{"a cluster's network now", networkResourceSuffix, rowValues{nameClusterID: null}, rowValues{nameClusterID: str("c")}, plain, nameClusterID},
		{"another owner", securityGroupResourceSuffix, rowValues{"owner_kind": null}, rowValues{"owner_kind": str("vpc")}, plain, "owner_kind"},
		{"another share type", fileStoreResourceSuffix, rowValues{"share_type": str("a")}, rowValues{"share_type": str("b")}, plain, "share_type"},
		{"no export recorded", fileStoreResourceSuffix, rowValues{nameExportLocations: null}, nil, plain, ""},
		{"no export now", fileStoreResourceSuffix, nil, rowValues{nameExportLocations: null}, plain, ""},
		{"other exports", fileStoreResourceSuffix, nil, rowValues{nameExportLocations: objects(export("s", "/b"))}, plain, nameExportLocations},
		{"one export left", fileStoreResourceSuffix, nil, rowValues{nameExportLocations: objects(export("t", "/a"), export("s", "/a"))}, plain, ""},
		{"another organization", projectResourceSuffix, rowValues{"organization_id": str("a")}, rowValues{"organization_id": str("b")}, plain, "organization_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := legacyRow{suffix: tc.suffix, values: rowValues{"id": str("x")}}
			live := legacyRow{suffix: tc.suffix, values: rowValues{"uid": str("u")}}
			for name := range legacyFixed[tc.suffix] {
				prior.values[name], live.values[name] = null, null
			}
			if tc.suffix == fileStoreResourceSuffix {
				prior.values[nameExportLocations], live.values[nameExportLocations] = objects(export("s", "/a")), objects(export("s", "/a"))
			}
			maps.Copy(prior.values, tc.prior)
			maps.Copy(live.values, tc.live)
			err := prior.contradiction(live, &legacyAnswer{id: "x", last: &tc.wire})
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLegacyNestedObjectIsComparedWhereRecorded(t *testing.T) {
	object := func(mtu, vlan any) tftypes.Value {
		return tftypes.NewValue(tftypes.Object{AttributeTypes: map[string]tftypes.Type{"mtu": tftypes.Number, "vlan": tftypes.String}},
			rowValues{"mtu": tftypes.NewValue(tftypes.Number, mtu), "vlan": tftypes.NewValue(tftypes.String, vlan)})
	}
	if !sameRecorded(object(nil, "7"), object(9000, "7")) {
		t.Error("a setting v0.1.0 left null counts as different")
	}
	if sameRecorded(object(nil, "7"), object(nil, "8")) || sameRecorded(object(nil, "7"), object(nil, nil)) {
		t.Error("another VLAN counts as the same")
	}
}
