//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccNetwork_FailedClaimGivesImportAdvice(t *testing.T) {
	fakeOnly(t, "it rewrites a lost network create's reads to report failure")
	t.Parallel()
	c, recorder, _, api, uid := lostNetworkClaim(t, "network-failed")
	recorder.setResponseEdit(func(resp *http.Response) error {
		if !pipelineResponseIs(resp, http.MethodGet, api, http.StatusOK) {
			return nil
		}
		return editPipelineResponseBody(resp, func(row map[string]any) { row["state"] = "failed" })
	})
	mark := recorder.mark()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("claiming a failed network exited %d, want 1:\n%s", code, out)
	}
	name := api[strings.LastIndexByte(api, '/')+1:]
	mustSay(t, "claiming a failed network", out, "The network this apply found has failed", "No state was recorded",
		"terraform import '<address>' "+accRegion+"/"+accProject+"/"+name)
	mustNotSay(t, "claiming a failed network", out, "Apply again with the same create token")
	requireNoManagedState(t, c)
	if got := fakeUID(t, api); got != uid {
		t.Errorf("failed claim changed the platform UID from %q to %q", uid, got)
	}
	for _, row := range recorder.snapshot()[mark:] {
		if row.method != http.MethodGet && (row.path == api || row.path == strings.TrimSuffix(api, "/"+name)) {
			t.Errorf("failed claim attempted a write: %+v", row)
		}
	}
}

func TestAccNetwork_ClaimKeepsRequestedPkey(t *testing.T) {
	fakeOnly(t, "it makes the fake report the backend's allocated PKey")
	t.Parallel()
	const name = "acc-claim-network-backend-pkey"
	config := infiniBandFlagsConfig(name, claimTokenInput, `    pkey = "0x10"`+"\n")
	checkDifferentPKeyRefusal(t, name, config)
}

func TestAccNetwork_ClaimRefusesADifferentPkeyWithoutPartition(t *testing.T) {
	fakeOnly(t, "it makes the fake report the backend's allocated PKey")
	t.Parallel()
	const name = "acc-claim-network-pkey-no-partition"
	config := string(hclwrite.Format(fmt.Appendf(nil, `
resource %q "test" {
  id = %q
%s  infiniband = {
    pkey = "0x10"
  }
}
`, networkType, name, claimTokenInput)))
	checkDifferentPKeyRefusal(t, name, config)
}

func checkDifferentPKeyRefusal(t *testing.T, name, config string) {
	t.Helper()
	c, recorder, api, collection, uid := lostPkeyClaim(t, name, config)
	mark := recorder.mark()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("claiming a network with another PKey exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "claiming an InfiniBand network", out, "Cannot confirm a create-only setting on the claimed network",
		"The network has another `infiniband.pkey` than the configuration", "Nothing was changed or recorded in state")
	requireNoManagedState(t, c)
	if got := fakeUID(t, api); got != uid {
		t.Errorf("refused claim changed the platform UID from %q to %q", uid, got)
	}
	for _, row := range recorder.snapshot()[mark:] {
		if row.method != http.MethodGet && (row.path == api || row.path == collection) {
			t.Errorf("refused claim sent a write: %+v", row)
		}
	}
}

// lostPkeyClaim interrupts an InfiniBand network create once the platform
// accepts it, then makes the fake report PKey 0x22 for the network.
func lostPkeyClaim(t *testing.T, name, config string) (c *cliRun, recorder *pipelineRecorder, api, collection, uid string) {
	t.Helper()
	collection = fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks", accRegion, accProject)
	api = collection + "/" + name
	c = newCLIRun(t)
	t.Cleanup(func() { deleteFakeFixture(t, api) })
	recorder = newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.addEnv("TF_VAR_create_token", name)
	c.write(claimTokenVariable + config)
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, collection)
	killClaimApply(t, c, gate.accepted, gate.release)
	requireNoManagedState(t, c)
	uid = fakeUID(t, api)
	recorder.setResponseEdit(func(resp *http.Response) error {
		if !pipelineResponseIs(resp, http.MethodGet, api, http.StatusOK) {
			return nil
		}
		return editPipelineResponseBody(resp, func(row map[string]any) {
			fabric, ok := row["infiniband"].(map[string]any)
			if !ok {
				t.Error("the fake network has no InfiniBand settings")
				return
			}
			fabric["pkey"] = "0x22"
		})
	})
	return c, recorder, api, collection, uid
}
