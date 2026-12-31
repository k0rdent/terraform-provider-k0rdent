package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestSecurityGroupTakeoverChecksRulesAtSend(t *testing.T) {
	t.Parallel()
	rule := ruleModel{Action: types.StringValue("permit"), Protocol: types.StringValue("tcp"),
		SourcePrefix: types.StringValue("203.0.113.0/24"), DestinationPrefix: types.StringValue("0.0.0.0/0"),
		DestinationPortRange: types.StringValue("443")}
	concurrent := rule
	concurrent.DestinationPortRange = types.StringValue("853")
	platform := &claimedPlatform{body: map[string]any{
		"id": "sg1", "uid": identityHeld, "state": "active",
		"rules": rulesRequest(securityGroupModel{}),
		"tags":  map[string]any{createTokenTag(): claimedToken},
	}}
	meta := platform.client(t)
	wire, ok := meta.Client.ClientInterface.(*k0rdent.Client)
	if !ok {
		t.Fatal("the test needs the wire client")
	}
	wire.RequestEditors = append(wire.RequestEditors, func(_ context.Context, req *http.Request) error {
		if req.Method == http.MethodPatch {
			platform.body["rules"] = rulesRequest(securityGroupModel{Egress: []ruleModel{concurrent}})
		}
		return nil
	})
	r := withMeta(&securityGroupResource{}, meta)
	target := clusterTarget{region: "test", project: "test"}
	key := createKey{id: "sg1", token: claimedToken, durableToken: true}
	read := claimedSecurityGroup(meta, target, createdAs{id: "sg1", uid: identityHeld, claimed: true}, key)
	plan := securityGroupModel{ID: types.StringValue("sg1"), Tags: tagsOf(), TagsAll: tagsOf(), Ingress: []ruleModel{rule}}
	ctx := withPermit(t.Context(), func(context.Context) error { return nil })
	_, ds := r.reconcileSecurityGroupClaim(ctx, target, "sg1", claimedToken, plan, read)
	if len(platform.patches) != 0 || !ds.HasError() || !strings.Contains(diagText(ds), "rules changed during takeover") {
		t.Fatalf("sent %d PATCH requests, diagnostics are %s", len(platform.patches), diagText(ds))
	}
}
