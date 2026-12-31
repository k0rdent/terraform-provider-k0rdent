package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func TestSecurityGroupTakeoverRefusesRulesChangedAfterRead(t *testing.T) {
	t.Parallel()
	wireRule := func(port string) map[string]any {
		return map[string]any{"action": "permit", "protocol": "tcp",
			"sourcePrefix": "203.0.113.0/24", "destinationPrefix": "0.0.0.0/0", "destinationPortRange": port}
	}
	before := map[string]any{"ingress": []any{wireRule("22")}, "egress": []any{wireRule("53")}}
	concurrent := map[string]any{"ingress": before["ingress"], "egress": []any{wireRule("53"), wireRule("853")}}
	platform := &claimedPlatform{body: map[string]any{
		"id": "sg1", "uid": identityHeld, "state": "active", "rules": before,
		"tags": map[string]any{createTokenTag(): claimedToken},
	}}
	r := withMeta(&securityGroupResource{}, platform.client(t))
	target := clusterTarget{region: "test", project: "test"}
	key := createKey{id: "sg1", token: claimedToken, durableToken: true}
	read := claimedSecurityGroup(r.meta, target, createdAs{id: "sg1", uid: identityHeld, claimed: true}, key)
	plan := securityGroupModel{ID: types.StringValue("sg1"), Tags: tagsOf(), TagsAll: tagsOf(),
		Ingress: []ruleModel{{Action: types.StringValue("permit"), Protocol: types.StringValue("tcp"),
			SourcePrefix: types.StringValue("203.0.113.0/24"), DestinationPrefix: types.StringValue("0.0.0.0/0"),
			DestinationPortRange: types.StringValue("2222")}}}

	first := true
	racingRead := func(ctx context.Context) (*securitygroup.Group, *http.Response, []byte, error) {
		got, response, raw, err := read(ctx)
		if first {
			first = false
			platform.body["rules"] = concurrent
		}
		return got, response, raw, err
	}
	ctx := withPermit(t.Context(), func(context.Context) error { return nil })
	_, ds := r.reconcileSecurityGroupClaim(ctx, target, "sg1", claimedToken, plan, racingRead)
	ports := rulePorts(t, platform.body["rules"], nameEgress)
	if len(platform.patches) != 0 || len(ports) != 2 || !ds.HasError() || !strings.Contains(diagText(ds), "terraform apply") {
		t.Fatalf("takeover sent %d PATCH requests, egress ports are %v, diagnostics are %s", len(platform.patches), ports, diagText(ds))
	}

	_, ds = r.reconcileSecurityGroupClaim(ctx, target, "sg1", claimedToken, plan, read)
	if len(platform.patches) != 1 || ds.HasError() {
		t.Fatalf("retry sent %d PATCH requests, diagnostics are %s", len(platform.patches), diagText(ds))
	}
	if got := strings.Join(rulePorts(t, platform.body["rules"], nameEgress), ","); got != "53,853" {
		t.Fatalf("egress after retry = %s", got)
	}
}
