package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAccNetwork_CreatePermissionGuidance(t *testing.T) { //nolint:paralleltest // Counts writes to the shared fake.
	fakeOnly(t, "refuses one network create before it reaches the fake")
	c := newCLIRun(t)
	const name = "acc-network-permission"
	collection := fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks", accRegion, accProject)
	creates := countRequests(t, http.MethodPost, collection)
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodPost || req.URL.Path != collection {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"error":{"code":403,"message":"forbidden","requestId":"fixture-network-permission"}}`)
		return true
	})
	c.write(evpnConfig(name, "acceptance"))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("permission refusal exited %d:\n%s", code, out)
	}
	mustSay(t, "network creation denied", out, "Could not create the network", "403 Forbidden",
		"Ask a project administrator", "compute-admin", "Request id: fixture-network-permission")
	requireNoManagedState(t, c)
	creates(0)
}

func TestAccNetwork_CreateResumesOnlyWithItsToken(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	fakeOnly(t, "seeds a network to represent an accepted create that never returned state")
	c := newCLIRun(t)
	const name = "acc-network-create-token"
	const token = "accepted-network-create"
	const otherToken = "another-network-create"
	collection := fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks", accRegion, accProject)
	api := collection + "/" + name
	body := fmt.Sprintf(`{"id":%q,"type":"evpn","displayName":"acceptance","mtu":9000,"evpn":{"type":"l3vpn"},"tags":{"team":"ml",%q:%q}}`,
		name, createTokenKey, token)
	if err := postFake(collection, body); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if status, result := sendFake(t, http.MethodDelete, api, ""); status != http.StatusNoContent && status != http.StatusNotFound {
			t.Errorf("remove fixture network: HTTP %d %s", status, result)
		}
	})
	uid := fakeUID(t, api)
	noCreates := countRequests(t, http.MethodPost, collection)
	config := strings.Replace(evpnConfig(name, "acceptance"), `  display_name`, `  create_token = var.create_token
  display_name`, 1) + `
variable "create_token" {
  type      = string
  ephemeral = true
}
`
	c.write(config)
	c.addEnv("TF_VAR_create_token", otherToken)
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("a second configuration with another token exited %d:\n%s", code, out)
	}
	mustSay(t, "refusing a network held under another token", out, "already exists", "does not exactly match")
	mustNotSay(t, "refusing a network held under another token", out, "terraform import")
	requireNoManagedState(t, c)
	noCreates(0)

	c.addEnv("TF_VAR_create_token", token)
	c.must("apply", "-auto-approve")
	mustSay(t, "network in Terraform state", c.must("state", "list"), networkAddr)
	requireNetworkTokenAbsent(t, c, token, otherToken)
	if got := fakeUID(t, api); got != uid {
		t.Fatalf("resumed network UID = %q, want %q", got, uid)
	}
	noCreates(0)
	c.must("plan", "-detailed-exitcode")

	// Import keeps the existing identity and the token stays out of state.
	c.must("state", "rm", networkAddr)
	c.write(adopt(config, networkType, accRegion+"/"+accProject+"/"+name))
	c.must("apply", "-auto-approve")
	requireNetworkTokenAbsent(t, c, token, otherToken)
	c.must("plan", "-detailed-exitcode")

	// Updating tags must leave the original create ownership in place.
	c.write(strings.Replace(config, `team = "ml"`, `team = "ops"`, 1))
	c.addEnv("TF_VAR_create_token", otherToken)
	c.must("apply", "-auto-approve")
	if tags := fakeTags(t, api); tags[createTokenKey] != token || tags["team"] != "ops" {
		t.Fatal("network update did not preserve create ownership and apply the requested tag")
	}
	if got := fakeUID(t, api); got != uid {
		t.Fatalf("updated network UID = %q, want %q", got, uid)
	}
	requireNetworkTokenAbsent(t, c, token, otherToken)
	noCreates(0)
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	if status, _, err := readFake(api); err != nil || status != http.StatusNotFound {
		t.Fatalf("read after destroy = %d, %v", status, err)
	}
}

func requireNetworkTokenAbsent(t *testing.T, c *cliRun, tokens ...string) {
	t.Helper()
	state := c.must("state", "pull")
	for _, token := range tokens {
		if strings.Contains(state, token) {
			t.Fatal("the write-only network create token is in state")
		}
	}
}
