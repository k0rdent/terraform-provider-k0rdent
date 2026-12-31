package acceptance

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

// A delete-first replacement receives the apply's ephemeral input only when
// the CLI plans the create again. Record what the delete received.
func TestAccReplacement_SavedPlanTokenArrivesAfterDelete(t *testing.T) {
	fakeOnly(t, "it counts writes and traces provider requests against the fake")
	t.Parallel()
	c := newCLIRun(t)
	const old, taken = "acc-saved-token-old", "acc-saved-token-taken"
	const planned, changed = "saved-plan-token", "different-apply-token"
	collection := generatedProjectPath + accProject + "/networking/networks"
	seedNetwork(t, taken, fmt.Sprintf(`{"id":%q,"type":"evpn","displayName":"acceptance","mtu":9000,"evpn":{"type":"l3vpn"},"vlan":{"id":"auto"},"tags":{"team":"ml","terraform-provider-k0rdent/create-token":%q}}`, taken, planned))

	config := func(id string) string {
		return "variable \"token\" {\n  type = string\n  ephemeral = true\n}\n" +
			inLast(evpnConfig(id, "acceptance"), "  allow_replace = true\n  create_token = var.token\n")
	}
	c.addEnv("TF_VAR_token", planned)
	c.write(config(old))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	deletes := countRequests(t, http.MethodDelete, collection+"/"+old)
	takenUID := fakeUID(t, collection+"/"+taken)
	c.write(config(taken))
	mustSay(t, "the plan", c.must("plan", "-out=saved.tfplan"), "Use the same `create_token` for the plan and the apply")

	trace := t.TempDir()
	c.addEnv("TF_LOG_SDK_PROTO_DATA_DIR", trace)
	c.addEnv("TF_VAR_token", changed)
	out, code := c.runCode("apply", "saved.tfplan")
	c.addEnv("TF_LOG_SDK_PROTO_DATA_DIR", "")
	if code != 1 {
		t.Fatalf("the saved apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the apply", out, "Destruction complete", "already exists")
	deletes(1)
	if uid := fakeUID(t, collection+"/"+taken); uid != takenUID {
		t.Fatalf("the destination now has UID %q, want %q", uid, takenUID)
	}
	requireNoManagedState(t, c)
	requireLateTokenTrace(t, trace, changed)
}

func requireLateTokenTrace(t *testing.T, trace, token string) {
	t.Helper()
	requests, err := filepath.Glob(filepath.Join(trace, "*_Request_Config.msgpack"))
	if err != nil {
		t.Fatal(err)
	}
	sawDelete := false
	for _, name := range requests {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "_ApplyResourceChange_Request_Config.msgpack") {
			null, err := (tfprotov6.DynamicValue{MsgPack: data}).IsNull()
			if err != nil {
				t.Fatal(err)
			}
			sawDelete = sawDelete || null
		}
		if bytes.Contains(data, []byte(token)) {
			if !sawDelete || !strings.HasSuffix(name, "_ValidateResourceConfig_Request_Config.msgpack") {
				t.Fatalf("the changed token first appeared in %s, after a delete: %t", filepath.Base(name), sawDelete)
			}
			t.Log("trace: ApplyResourceChange received null Config for the delete. The changed token first appeared in the later ValidateResourceConfig for the create. The fake received one DELETE.")
			return
		}
	}
	t.Fatal("the trace did not show a delete with null configuration before the create plan with the changed token")
}
