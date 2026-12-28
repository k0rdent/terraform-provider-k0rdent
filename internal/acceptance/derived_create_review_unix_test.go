//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// TestAccGeneratedCreate_FailedTakeoverFailsTheApply checks that apply exits 1
// without writing to a failed object from a previous run. Only the file store
// in these cases identifies creation as the failed operation. Terraform taints
// its row and replaces it on the next apply. The other objects get no row until
// they recover and a later apply adopts them.
func TestAccGeneratedCreate_FailedTakeoverFailsTheApply(t *testing.T) {
	fakeOnly(t, "it makes the first admitted create report a terminal failure")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if !slices.Contains([]string{"file-store", "subnet", "vpc-peering", "security-group"}, tc.name) {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			if tc.parent != "" {
				original := tc.parentID[strings.LastIndex(tc.parentID, "/")+1:]
				unique := strings.ReplaceAll(original, "acc-derived-", "acc-failed-takeover-")
				rename := strings.NewReplacer(original, unique)
				tc.parent = rename.Replace(tc.parent)
				tc.parentID = rename.Replace(tc.parentID)
				tc.collection = rename.Replace(tc.collection)
				tc.fields = rename.Replace(tc.fields)
				c.write(tc.parent)
				c.must("apply", "-auto-approve")
				t.Cleanup(func() {
					if tc.resource == peeringType {
						cancelAndRemoveFromFake(t, tc.parentID)
					} else {
						removeGeneratedCreateFixture(t, tc.parentID)
					}
				})
			}
			marker := "acc-failed-derived-takeover-" + tc.name
			c.addEnv("TF_VAR_create_token", marker)
			recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
			c.write(tc.parent + generatedCreateConfig(tc.resource, marker, tc.fields, true))
			id := killGeneratedCreate(t, c, recorder, admitted, tc.collection)
			api := tc.collection + "/" + id
			if tc.parent != "" {
				t.Cleanup(func() {
					removeGeneratedCreateFixture(t, api)
					awaitFakeGone(t, api)
				})
			}
			uid := fakeUID(t, api)
			recorder.setResponseEdit(func(resp *http.Response) error {
				if !pipelineResponseIs(resp, http.MethodGet, api, http.StatusOK) {
					return nil
				}
				return editPipelineResponseBody(resp, func(row map[string]any) { row["state"] = "failed" })
			})
			out, code := c.runCode("apply", "-auto-approve", "-no-color")
			if code != 1 {
				t.Fatalf("taking over a failed object exited %d, want 1:\n%s", code, out)
			}
			requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
			if got := fakeUID(t, api); got != uid {
				t.Errorf("the takeover changed the UID from %q to %q", uid, got)
			}
			proven := tc.resource == fileStoreType
			if proven {
				mustSay(t, "failed takeover", out, "create failed", id, "the next plan replaces it")
				if row := c.cliInstance(tc.resource + ".test"); row.Attributes.UID != uid || row.Status != "tainted" {
					t.Errorf("state holds UID %q with status %q, want %q tainted", row.Attributes.UID, row.Status, uid)
				}
			} else {
				mustSay(t, "failed takeover", out, "this apply found has failed", id, "No state was recorded")
				if rows := c.must("state", "list"); strings.Contains(rows, tc.resource+".") {
					t.Errorf("the failed object got a row:\n%s", rows)
				}
			}

			recorder.setResponseEdit(nil)
			c.must("apply", "-auto-approve")
			row := c.cliInstance(tc.resource + ".test")
			if row.Status == "tainted" || row.Attributes.UID != fakeUID(t, api) || (row.Attributes.UID == uid) == proven {
				t.Errorf("the next apply left UID %q with status %q, first UID %q, want a replacement: %t", row.Attributes.UID, row.Status, uid, proven)
			}
			c.must("destroy", "-auto-approve")
		})
	}
}

func TestAccGeneratedCreate_RefusesSharedTokenAcrossInstances(t *testing.T) {
	fakeOnly(t, "it checks the platform received no creates for a rejected pair")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if tc.name != "network" && tc.name != "file-store" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			marker := "acc-shared-create-token-" + tc.name
			id := recovery.DeriveCreateID(accProject, accRegion, strings.TrimPrefix(tc.resource, provider.ResourcePrefix()), marker)
			c.addEnv("TF_VAR_create_token", marker)
			recorder, _ := recordGeneratedCreates(t, c, tc.collection)
			cfg := claimTokenVariable + fmt.Sprintf("resource %q \"test\" {\n  count = 2\n  display_name = \"%s-${count.index}\"\n%s%s}\n",
				tc.resource, marker, claimTokenInput, tc.fields)
			c.write(string(hclwrite.Format([]byte(cfg))))
			for _, args := range [][]string{{"plan", "-no-color"}, {"apply", "-auto-approve", "-no-color"}} {
				out, code := c.runCode(args...)
				if code != 1 {
					t.Fatalf("%s with a shared create token exited %d, want 1:\n%s", args[0], code, out)
				}
				mustSay(t, args[0], out, "Duplicate create token for "+tc.resource,
					fmt.Sprintf("Another instance in this configuration or state has the same ID, %q, which comes from this `create_token`", id),
					"unique per instance", "`each.key`", "`count.index`", "with "+tc.resource+".test[")
			}
			requireGeneratedCreatePosts(t, recorder, tc.collection)
			requireNoManagedState(t, c)
			assertGeneratedObjects(t, tc.collection, marker, nil)
		})
	}
}

func TestAccGeneratedCreate_RefusesActiveWebhookReplacement(t *testing.T) {
	fakeOnly(t, "it checks the active twin across replacement planning paths")
	t.Parallel()
	for _, mode := range []string{"replace", "saved-plan", "replace-triggered-by"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			marker := "acc-active-cbd-hook-" + mode
			lifecycle := "    create_before_destroy = true\n"
			if mode == "replace-triggered-by" {
				lifecycle += "    replace_triggered_by  = [terraform_data.rev]\n"
			}
			cfg := reviewWebhookConfig(webhookURL(marker), marker, lifecycle)
			if mode == "replace-triggered-by" {
				cfg += `resource "terraform_data" "rev" { input = "first" }` + "\n"
			}
			c, recorder, first := startReviewWebhook(t, cfg)

			replace := "-replace=" + webhookType + ".test"
			var out string
			var code int
			switch mode {
			case "replace":
				out, code = c.runCode("apply", "-auto-approve", "-no-color", replace)
			case "saved-plan":
				c.must("plan", "-out=replace.tfplan", replace)
				out, code = c.runCode("apply", "-no-color", "replace.tfplan")
			case "replace-triggered-by":
				c.write(strings.Replace(cfg, `input = "first"`, `input = "second"`, 1))
				out, code = c.runCode("apply", "-auto-approve", "-no-color")
			}
			if code != 1 {
				t.Fatalf("active replacement exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "active webhook replacement", out, first, "`create_before_destroy`",
				"Terraform sends the create request without the replaced ID",
				"remove `create_before_destroy`", "deliveries to pause for a few seconds",
				"make `url` distinct", "`?rev=2`")
			mustNotSay(t, "active webhook replacement", out, "terraform import <address> "+first)
			requireGeneratedCreatePosts(t, recorder, generatedWebhooks, http.StatusCreated)
			if current := reviewWebhookID(t, c); current != first {
				t.Errorf("refusal changed the managed subscription from %q to %q", first, current)
			}
			if sequence := reviewWebhookRequests(recorder, first); !slices.Equal(sequence, []string{http.MethodPost}) {
				t.Fatalf("refusal sent additional subscription writes: %v", sequence)
			}
		})
	}
}

func TestAccGeneratedCreate_ReplacesWebhookBeforeDestroy(t *testing.T) {
	fakeOnly(t, "it checks write order for both replacement paths and a disabled twin")
	t.Parallel()
	for _, mode := range []string{"disabled", "remove-create-before-destroy", "distinct-url"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			marker := "acc-webhook-replacement-" + mode
			url := webhookURL(marker)
			const cbd = "    create_before_destroy = true\n"
			c, recorder, first := startReviewWebhook(t, reviewWebhookConfig(url, marker, cbd))
			want := []string{http.MethodPost, http.MethodPost, http.MethodDelete}
			switch mode {
			case "disabled":
				if err := disableWebhookOutOfBand(first); err != nil {
					t.Fatal(err)
				}
				c.must("apply", "-auto-approve")
			case "remove-create-before-destroy":
				c.write(reviewWebhookConfig(url, marker, ""))
				c.must("apply", "-auto-approve", "-replace="+webhookType+".test")
				want = []string{http.MethodPost, http.MethodDelete, http.MethodPost}
			case "distinct-url":
				c.write(reviewWebhookConfig(url+"?rev=2", marker, cbd))
				c.must("apply", "-auto-approve")
			}
			second := reviewWebhookID(t, c)
			if first == second {
				t.Fatalf("replacement kept the first subscription %q", first)
			}
			if sequence := reviewWebhookRequests(recorder, first); !slices.Equal(sequence, want) {
				t.Fatalf("creation and replacement requests = %v, want %v", sequence, want)
			}
			out := c.must("show", "-json")
			var state struct {
				Values struct {
					Root struct {
						Resources []struct {
							Values struct{ ID string }
						}
					} `json:"root_module"`
				}
			}
			if err := json.Unmarshal([]byte(out), &state); err != nil {
				t.Fatal(err)
			}
			resources := state.Values.Root.Resources
			if len(resources) != 1 || resources[0].Values.ID != second {
				t.Fatalf("replacement state = %v, want only %q", resources, second)
			}
			c.must("plan", "-detailed-exitcode")
		})
	}
}

func reviewWebhookConfig(url, seed, lifecycle string) string {
	const ready = "io.k0rdent.cluster.ready.v1"
	cfg := webhookConfigFixedSecret(url, []string{ready}, seed)
	if lifecycle == "" {
		return cfg
	}
	return strings.TrimSuffix(strings.TrimSpace(cfg), "}") + "  lifecycle {\n" + lifecycle + "  }\n}\n"
}

func startReviewWebhook(t *testing.T, config string) (*cliRun, *pipelineRecorder, string) {
	t.Helper()
	c := newCLIRun(t)
	c.write(config)
	recorder, _ := recordGeneratedCreates(t, c, generatedWebhooks)
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { c.run("destroy", "-auto-approve") })
	return c, recorder, reviewWebhookID(t, c)
}

func reviewWebhookRequests(recorder *pipelineRecorder, first string) []string {
	var sequence []string
	for _, event := range recorder.snapshot() {
		switch {
		case event.method == http.MethodPost && event.path == generatedWebhooks:
			sequence = append(sequence, event.method)
		case event.method == http.MethodDelete && event.path == generatedWebhooks+"/"+first:
			sequence = append(sequence, event.method)
		}
	}
	return sequence
}

func reviewWebhookID(t *testing.T, c *cliRun) string {
	t.Helper()
	out := c.must("state", "show", "-no-color", webhookType+".test")
	m := regexp.MustCompile(`(?m)^\s+id\s+=\s+"([0-9a-f-]{36})"`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("subscription has no state ID:\n%s", out)
	}
	return m[1]
}

func TestAccGeneratedCreate_AdoptsNetworkCreatedBySDK(t *testing.T) {
	fakeOnly(t, "an SDK caller creates the object before Terraform owns it")
	t.Parallel()
	c := newCLIRun(t)
	const token = "acc-sdk-create-token"
	const originalName = "acc-sdk-created-network"
	const plannedName = "acc-sdk-adopted-network"
	collection := generatedProjectPath + accProject + "/networking/networks"
	id := recovery.DeriveCreateID(accProject, accRegion, recovery.KindNetwork, token)
	c.addEnv("TF_VAR_create_token", token)
	recorder, _ := recordGeneratedCreates(t, c, collection)

	status, body := sendFake(t, http.MethodPost, collection, fmt.Sprintf(
		`{"id":%q,"displayName":%q,"type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"},"tags":{%q:%q}}`,
		id, originalName, recovery.CreateTokenTag, token))
	if status != http.StatusCreated {
		t.Fatalf("create SDK network: HTTP %d %s", status, body)
	}
	t.Cleanup(func() { removeGeneratedCreateFixture(t, collection+"/"+id) })
	uid := fakeUID(t, collection+"/"+id)
	c.write(generatedCreateConfig(networkType, plannedName, generatedNetworkFabric, true))
	c.must("apply", "-auto-approve")
	requireGeneratedCreatePosts(t, recorder, collection)
	assertClaimedNetworkMetadata(t, collection+"/"+id, "displayName", plannedName)
	if current := fakeUID(t, collection+"/"+id); current != uid {
		t.Errorf("SDK object UID changed from %q to %q", uid, current)
	}
	mustSay(t, "state after recovering the SDK create", c.must("state", "show", networkAddr), id)
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}
