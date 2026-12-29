package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

// A missing pool and an explicit empty list have different meanings on
// instance groups. Clusters keep a configured pool until it is reported.
func TestPriorStateCompute(t *testing.T) {
	ctx := t.Context()
	prior, d := clusterStateFrom(ctx, decodeInto[k0rdent.Cluster](t, `{"id":"tf-demo","nodePools":[{"id":"gpu-workers","nodeCount":2,"labels":{"role":"old"},"taints":[{"key":"old","effect":"NoSchedule"}]}]}`), testClusterPriorState(), defaultTags{})
	if d.HasError() {
		t.Fatal(d)
	}
	sizes, d := types.MapValueFrom(ctx, instanceGroupPoolObjectType(), map[string]instanceGroupPoolModel{"workers": {Size: types.Int64Value(2)}})
	if d.HasError() {
		t.Fatal(d)
	}
	group := instanceGroupModel{NodePool: sizes, ClusterType: prior.ClusterType, SSHAccess: sshAccessSet(t, sshUsersAsWritten())}
	const other = "/v1/regions/us-texas-1/compute/cluster-types/cpu-general"
	for _, tc := range []struct{ name, cluster, hosts string }{
		{"absent", `{}`, `{}`},
		{"changed", `{"clusterType":"` + other + `","nodePools":[{"id":"gpu-workers","nodeCount":4,"labels":{"role":"new"},"taints":[{"key":"new","effect":"NoExecute"}]}]}`, `{"clusterType":"` + other + `","nodePools":[{"nodePool":"workers","desiredCount":4}],"sshAccess":[{"username":"other"}]}`},
		{"cleared", `{"clusterType":"","nodePools":[{"id":"gpu-workers","nodeCount":0,"labels":{},"taints":[]}]}`, `{"clusterType":"","nodePools":[],"sshAccess":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, d := clusterStateFrom(ctx, decodeInto[k0rdent.Cluster](t, tc.cluster), prior, defaultTags{})
			if d.HasError() {
				t.Fatal(d)
			}
			g, d := instanceGroupStateFrom(ctx, decodeInto[k0rdent.InstanceGroup](t, tc.hosts), group)
			if d.HasError() {
				t.Fatal(d)
			}
			var pools map[string]clusterNodePoolModel
			if ds := c.NodePool.ElementsAs(ctx, &pools, false); ds.HasError() {
				t.Fatal(ds)
			}
			pool, ok := pools["gpu-workers"]
			if !ok {
				t.Fatal("lost configured pool")
			}
			switch tc.name {
			case "absent":
				if !c.NodePool.Equal(prior.NodePool) || !g.NodePool.Equal(sizes) || !g.SSHAccess.Equal(group.SSHAccess) || !c.ClusterType.Equal(prior.ClusterType) {
					t.Errorf("omitted values lost: %v %v %v %v", c.NodePool, g.NodePool, g.SSHAccess, c.ClusterType)
				}
			case "changed":
				if c.ClusterType.ValueString() != other || g.ClusterType.ValueString() != other {
					t.Errorf("binding change hidden: %v %v", c.ClusterType, g.ClusterType)
				}
				var users []sshUserModel
				if ds := g.SSHAccess.ElementsAs(ctx, &users, false); ds.HasError() || len(users) != 1 || users[0].Username.ValueString() != "other" {
					t.Errorf("SSH change hidden: %v", g.SSHAccess)
				}
				var taints []nodeTaintModel
				if ds := pool.EffectiveTaints.ElementsAs(ctx, &taints, false); ds.HasError() || len(taints) != 1 || taints[0].Key.ValueString() != "new" || stringElements(pool.Labels)["role"] != "new" || pool.NodeCount.ValueInt64() != 4 {
					t.Errorf("pool change hidden: %v", pool)
				}
				var hosts map[string]instanceGroupPoolModel
				if ds := g.NodePool.ElementsAs(ctx, &hosts, false); ds.HasError() || hosts["workers"].Size.ValueInt64() != 4 {
					t.Errorf("size change hidden: %v", g.NodePool)
				}
			case "cleared":
				if !c.ClusterType.Equal(prior.ClusterType) || c.ClusterTypeResolved.ValueString() != "" || g.ClusterType.ValueString() != "" {
					t.Errorf("empty binding: %v %v %v", c.ClusterType, c.ClusterTypeResolved, g.ClusterType)
				}
				if !pool.Labels.IsNull() || !pool.Taints.IsNull() || pool.NodeCount.ValueInt64() != 0 || len(g.NodePool.Elements()) != 0 || !g.SSHAccess.IsNull() {
					t.Errorf("clear hidden: %v %v %v", pool, g.NodePool, g.SSHAccess)
				}
			}
		})
	}
}

func TestPriorStateNetworkInputs(t *testing.T) {
	ctx := t.Context()
	prior := networkModel{EVPN: &networkEVPNModel{VlanID: types.StringValue("auto")}, InfiniBand: &networkIBModel{Pkey: types.StringValue("0x20")}}
	ranges, d := types.ListValueFrom(ctx, types.StringType, []string{"10.0.0.3"})
	if d.HasError() {
		t.Fatal(d)
	}
	sub := subnetModel{AddressPool: types.StringValue(poolPath), ExcludeRanges: ranges, AllocateGateway: types.BoolValue(true)}
	for _, tc := range []struct {
		name, vlan, key, subnet string
		resolved                types.String
	}{
		{"absent", `{}`, `{}`, `{}`, types.StringNull()},
		{"changed", `{"id":"42"}`, `{"pkey":"42"}`, `{"addressPool":"other","gateway":"10.0.0.1","excludeRanges":["10.0.0.2"]}`, types.StringValue("42")},
		{"cleared", `{"id":""}`, `{"pkey":""}`, `{"addressPool":"","gateway":null,"excludeRanges":[]}`, types.StringValue("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evpn, d := networkStateFrom(ctx, decodeInto[network.Network](t, `{"id":"n","type":"evpn","evpn":{"type":"l3vpn"},"vlan":`+tc.vlan+`}`), prior, defaultTags{})
			if d.HasError() || evpn.EVPN == nil || !evpn.EVPN.VlanID.Equal(prior.EVPN.VlanID) || !evpn.EVPN.VlanIDResolved.Equal(tc.resolved) {
				t.Errorf("VLAN: %+v %v", evpn.EVPN, d)
			}
			ib, d := networkStateFrom(ctx, decodeInto[network.Network](t, `{"id":"n","type":"infiniband","infiniband":`+tc.key+`}`), prior, defaultTags{})
			if d.HasError() || ib.InfiniBand == nil || !ib.InfiniBand.Pkey.Equal(prior.InfiniBand.Pkey) || !ib.InfiniBand.PkeyAllocated.Equal(tc.resolved) {
				t.Errorf("PKey: %+v %v", ib.InfiniBand, d)
			}
			got, d := subnetState(ctx, decodeInto[network.Subnet](t, tc.subnet), "n", sub)
			if d.HasError() || !got.AddressPool.Equal(sub.AddressPool) || !got.ExcludeRanges.Equal(ranges) || !got.AllocateGateway.Equal(sub.AllocateGateway) || (got.Gateway.ValueString() == "10.0.0.1") != (tc.name == "changed") {
				t.Errorf("subnet: %+v %v", got, d)
			}
		})
	}
}

func TestPriorStateMetadataAndScope(t *testing.T) {
	ctx := t.Context()
	old := types.StringValue("old")
	own := tagMap(t, map[string]string{"team": "old"})
	prior := tenantMetadata{DisplayName: old, Description: old, Tags: own, TagsAll: own}
	stored, d := fileStoreState(ctx, decodeInto[filestore.FileStore](t, `{"consumers":[{"ref":"old"}]}`), fileStoreModel{})
	if d.HasError() || len(stored.Consumers.Elements()) != 1 {
		t.Fatal(d, stored.Consumers)
	}
	hook := webhookSubscriptionModel{RotationOverlap: types.BoolValue(false), SecretWOVersion: types.Int64Value(4)}
	hook.CreatedAt = types.StringValue("2026-01-01T00:00:00Z")
	for _, tc := range []struct {
		name           string
		text           *string
		tags           *map[string]string
		store, webhook string
	}{
		{"absent", nil, nil, `{}`, `{}`},
		{"changed", ptr("new"), ptr(map[string]string{"team": "new"}), `{"consumers":[{"ref":"new"}]}`, `{"created_at":"2026-02-01T00:00:00Z"}`},
		{"cleared", ptr(""), ptr(map[string]string{}), `{"consumers":[]}`, `{"created_at":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, d := prior.readTagged(tc.text, tc.text, tagAnswerOf(tc.tags), defaultTags{})
			if d.HasError() || !m.DisplayName.Equal(stringOrNull(tc.text)) || !m.Description.Equal(stringOrNull(tc.text)) {
				t.Errorf("text: %v %v %v", m.DisplayName, m.Description, d)
			}
			want := map[string]string{}
			if tc.name == "changed" {
				want["team"] = "new"
			}
			wantTags(t, "tags_all", m.TagsAll, want)
			if tc.tags == nil {
				want = nil
			}
			wantTags(t, "tags", m.Tags, want)
			p := projectStateFrom(k0rdent.Project{OrganizationId: tc.text, Region: tc.text}, projectModel{OrganizationID: old, Region: old})
			org, region := old, old
			if tc.text != nil {
				org = types.StringValue(*tc.text)
			}
			if tc.name == "changed" {
				region = org
			}
			if !p.OrganizationID.Equal(org) || !p.Region.Equal(region) {
				t.Errorf("scope: %v %v", p.OrganizationID, p.Region)
			}
			fs, d := fileStoreState(ctx, decodeInto[filestore.FileStore](t, tc.store), stored)
			if d.HasError() || fs.Consumers.IsNull() || fs.Consumers.Elements()["old"] != nil || (fs.Consumers.Elements()["new"] != nil) != (tc.name == "changed") {
				t.Errorf("consumers: %v %v", fs.Consumers, d)
			}
			w, d := observedWebhookSubscriptionState(ctx, decodeInto[webhook.Subscription](t, tc.webhook), hook)
			created := hook.CreatedAt
			if tc.name == "changed" {
				created = types.StringValue("2026-02-01T00:00:00Z")
			}
			if d.HasError() || !w.CreatedAt.Equal(created) || !w.SecretWOVersion.Equal(hook.SecretWOVersion) || !w.RotationOverlap.Equal(hook.RotationOverlap) {
				t.Errorf("webhook: %v %v %v %v", w.CreatedAt, w.SecretWOVersion, w.RotationOverlap, d)
			}
		})
	}
}

func TestPriorStateReferenceSpelling(t *testing.T) {
	prior := vpcPeeringModel{}
	prior.RemoteVPC = types.StringValue("far")
	target := clusterTarget{region: "test", project: "test"}
	r := &vpcPeeringResource{}
	for _, tc := range []struct {
		name                 string
		remote, port         *string
		wantRemote, wantPort types.String
	}{
		{"absent", nil, nil, types.StringNull(), types.StringNull()},
		{"equivalent", ptr("/v1/regions/test/projects/test/networking/vpcs/far"), ptr("80"), prior.RemoteVPC, types.StringValue("80-80")},
		{"changed", ptr("other"), ptr("81"), types.StringValue("other"), types.StringValue("81")},
		{"cleared", ptr(""), ptr(""), types.StringValue(""), types.StringValue("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, d := r.projectVPCPeering(target, k0rdent.VPCPeering{RemoteVpc: tc.remote}, "near", prior)
			if d.HasError() || !got.RemoteVPC.Equal(tc.wantRemote) {
				t.Errorf("remote=%v, want %v: %v", got.RemoteVPC, tc.wantRemote, d)
			}
			spelling := types.StringValue("80-80")
			rules := rulesFrom([]k0rdent.SecurityGroupRule{{SourcePortRange: tc.port, DestinationPortRange: tc.port}}, []ruleModel{{SourcePortRange: spelling, DestinationPortRange: spelling}})
			if len(rules) != 1 || !rules[0].SourcePortRange.Equal(tc.wantPort) || !rules[0].DestinationPortRange.Equal(tc.wantPort) {
				t.Errorf("ports: %v, want %v", rules, tc.wantPort)
			}
		})
	}
}

func TestPriorStateSSHKeys(t *testing.T) {
	old := []string{"old"}
	changed := []string{"new"}
	prior := sshAccessSet(t, []k0rdent.SshUser{{Username: "user", SshPublicKeys: &old}})
	for _, tc := range []struct {
		name string
		keys *[]string
		want []string
	}{
		{"absent", nil, old},
		{"changed", &changed, changed},
		{"cleared", &[]string{}, old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An empty key echo for an existing user is not proof of revocation.
			users := []k0rdent.SshUser{{Username: "user", SshPublicKeys: tc.keys}, {Username: "another"}}
			got, d := sshAccessState(t.Context(), &users, prior)
			users[0].SshPublicKeys = &tc.want
			want := sshAccessSet(t, users)
			if d.HasError() || !got.Equal(want) {
				t.Errorf("users = %v, want %v: %v", got, want, d)
			}
		})
	}
}

// TestPriorStateSSHEmptyFields checks that each user's empty sudo and display
// name fields survive a read only if state already held empty values. The
// platform omits these fields when empty.
func TestPriorStateSSHEmptyFields(t *testing.T) {
	user := func(name string, sudo, displayName *string) sshUserModel {
		return sshUserModel{Username: types.StringValue(name), Sudo: stringOrNull(sudo), DisplayName: stringOrNull(displayName),
			SSHPublicKeys: types.ListNull(types.StringType), Credentials: types.ListNull(types.StringType)}
	}
	setOf := func(users ...sshUserModel) types.Set {
		set, d := types.SetValueFrom(t.Context(), sshUserObjectType(), users)
		if d.HasError() {
			t.Fatal(d)
		}
		return set
	}
	prior := setOf(user("empty", ptr(""), ptr("")), user("set", ptr("ALL"), ptr("Set")))
	for _, tc := range []struct {
		name     string
		answered []k0rdent.SshUser
		want     types.Set
	}{
		{"left out", []k0rdent.SshUser{{Username: "another"}, {Username: "set"}, {Username: "empty"}},
			setOf(user("another", nil, nil), user("set", nil, nil), user("empty", ptr(""), ptr("")))},
		{"changed", []k0rdent.SshUser{{Username: "empty", Sudo: ptr("ALL")}}, setOf(user("empty", ptr("ALL"), ptr("")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, d := sshAccessState(t.Context(), &tc.answered, prior)
			if d.HasError() || !got.Equal(tc.want) {
				t.Errorf("users = %v, want %v: %v", got, tc.want, d)
			}
		})
	}
}

func TestPriorStateKubernetesVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		omit bool
		want types.String
	}{
		{"new binding", false, types.StringValue(k8sAt(2))},
		{"new binding without a version", true, types.StringNull()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &upgradeAPI{bound: 2, state: "active", workers: 2, bmaas: map[int]bool{2: tc.omit}}
			prior := clusterValues(verRef(1), verRef(1), 2, "active")
			prior["kubernetes_version"] = str(k8sAt(1))
			resp := refresh(t, api, prior)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			if got := stateValue(t, resp.State, "kubernetes_version"); !got.Equal(tc.want) {
				t.Errorf("version = %v, want %v", got, tc.want)
			}
		})
	}
}

func clusterStateFrom(ctx context.Context, c k0rdent.Cluster, prior clusterModel, defaults defaultTags) (clusterModel, diag.Diagnostics) {
	return clusterObservationStateFrom(ctx, cluster.FromWire(c), prior, defaults)
}

func instanceGroupStateFrom(ctx context.Context, g k0rdent.InstanceGroup, prior instanceGroupModel) (instanceGroupModel, diag.Diagnostics) {
	return instanceGroupState(ctx, instancegroup.FromWire(g), prior, nil)
}
