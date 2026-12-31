//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const generatedWebhooks = "/v1/regions/global/notifications/webhooks"

var (
	generatedProjectPath   = "/v1/regions/" + accRegion + "/projects/"
	derivedCreateIDPattern = regexp.MustCompile(`^tf-[0-9a-f]{16}$`)
	madeUpCreateIDPattern  = regexp.MustCompile(`^tf-[0-9a-f]{20}$`)
)

type generatedCreateCase struct {
	name, resource, collection, fields string
	parent, parentID                   string
	edit                               bool
}

func generatedCreateCases() []generatedCreateCase { return generatedCreateCasesUnder("acc-derived") }

// generatedCreateCasesUnder starts the names of the parents with prefix.
func generatedCreateCasesUnder(prefix string) []generatedCreateCase {
	scope := generatedProjectPath + accProject
	networks := scope + "/networking/networks"
	subnetNetwork, peeringOwner := prefix+"-subnet-network", prefix+"-peering-owner"
	return []generatedCreateCase{
		{name: "network", resource: networkType, collection: networks, fields: generatedNetworkFabric, edit: true},
		{name: "subnet", resource: subnetType, collection: networks + "/" + subnetNetwork + "/subnets",
			parent: evpnConfig(subnetNetwork, subnetNetwork), parentID: networks + "/" + subnetNetwork,
			fields: fmt.Sprintf(`  network = %s.test.id
  address_pool = %q
  prefix_length = 24
`, networkType, "/v1/regions/"+accRegion+"/networking/address-pools/"+accAddressPool)},
		{name: "security-group", resource: securityGroupType, collection: scope + "/networking/security-groups", edit: true,
			fields: `  ingress {
    name = "allow-ssh"
    action = "permit"
    protocol = "tcp"
    source_prefix = "203.0.113.0/24"
    destination_prefix = "0.0.0.0/0"
    destination_port_range = "22"
  }
`},
		{name: "file-store", resource: fileStoreType, collection: scope + "/storage/file-stores", edit: true,
			fields: "  share_type = \"general\"\n  capacity_gib = 1024\n"},
		{name: "vpc-peering", resource: peeringType, collection: scope + "/networking/vpcs/vpc-" + peeringOwner + "/peerings",
			parent: clusterConfig(peeringOwner, 1), parentID: peeringOwner,
			fields: fmt.Sprintf("  vpc = %q\n  remote_vpc = %q\n  depends_on = [%s.test]\n", "vpc-"+peeringOwner,
				generatedProjectPath+"other/networking/vpcs/vpc-inference", clusterType)},
		{name: "project", resource: projectType, collection: "/v1/regions/global/organizations/" + accOrg + "/projects",
			fields: fmt.Sprintf("  organization_id = %q\n", accOrg), edit: true},
	}
}

const generatedNetworkFabric = `  evpn = {
    service_type = "l3vpn"
    vlan_id = "auto"
  }
`

func generatedCreateConfig(resourceType, display, fields string, token bool) string {
	variable, input := "", ""
	if token {
		variable, input = claimTokenVariable, claimTokenInput
	}
	config := variable + fmt.Sprintf("resource %q \"test\" {\n  display_name = %q\n%s%s}\n", resourceType, display, input, fields)
	return string(hclwrite.Format([]byte(config)))
}

func TestAccGeneratedCreate_ReusesTheFirstIDAfterRunnerLoss(t *testing.T) {
	fakeOnly(t, "it kills Terraform after the fake admits a create")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkGeneratedCreateRetry(t, tc)
		})
	}
}

// applyGeneratedParent makes what the case's object needs, if it needs any.
func applyGeneratedParent(t *testing.T, c *cliRun, tc generatedCreateCase) {
	t.Helper()
	if tc.parent == "" {
		return
	}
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

// requireNoGeneratedRow checks that an apply that didn't finish saved no row
// for the case's object.
func requireNoGeneratedRow(t *testing.T, c *cliRun, tc generatedCreateCase) {
	t.Helper()
	if tc.parent == "" {
		requireNoManagedState(t, c)
	} else if out := c.must("state", "list"); slices.Contains(strings.Fields(out), tc.resource+".test") {
		t.Fatalf("the apply that didn't finish saved the child:\n%s", out)
	}
}

func checkGeneratedCreateRetry(t *testing.T, tc generatedCreateCase) {
	t.Helper()
	c := newCLIRun(t)
	applyGeneratedParent(t, c, tc)
	marker := "acc-derived-create-" + tc.name
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	c.write(tc.parent + generatedCreateConfig(tc.resource, marker, tc.fields, true))
	c.must("plan")
	id := killGeneratedCreate(t, c, recorder, admitted, tc.collection)
	t.Cleanup(func() { removeGeneratedCreateFixture(t, tc.collection+"/"+id) })
	address := tc.resource + ".test"
	requireNoGeneratedRow(t, c, tc)
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
	assertGeneratedObjects(t, tc.collection, marker, []string{id})

	display := marker
	if tc.edit {
		display += "-edited"
		c.write(tc.parent + generatedCreateConfig(tc.resource, display, tc.fields, true))
	}
	mustSay(t, "plan to recover the interrupted create", c.must("plan", "-no-color"),
		"An object already exists at the derived ID", `This apply takes over "`+id+`"`, "You don't need to do anything")
	c.must("apply", "-auto-approve")
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
	assertGeneratedObjects(t, tc.collection, marker, []string{id})
	assertClaimedNetworkMetadata(t, tc.collection+"/"+id, "displayName", display)
	out := c.must("state", "show", address)
	mustSay(t, "recovered state", out, `id = "`+id+`"`)
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}

func TestAccGeneratedCreate_TheSameTokenCreatesAnObjectInEachProject(t *testing.T) {
	fakeOnly(t, "it compares objects in two projects in the fake")
	t.Parallel()
	var ids []string
	for _, project := range []string{accProject, "example"} {
		c := newCLIRun(t)
		c.addEnv("TF_VAR_create_token", "acc-derived-across-projects")
		collection := generatedProjectPath + project + "/networking/networks"
		recorder, admitted := recordGeneratedCreates(t, c, collection)
		c.write(generatedCreateConfig(networkType, "acc-derived-scope-"+project,
			fmt.Sprintf("  project = %q\n", project)+generatedNetworkFabric, true))
		c.must("apply", "-auto-approve")
		requireGeneratedCreatePosts(t, recorder, collection, http.StatusCreated)
		id := admitted.id(t)
		assertGeneratedObjects(t, collection, "acc-derived-scope-"+project, []string{id})
		c.must("plan", "-detailed-exitcode")
		ids = append(ids, id)
	}
	if ids[0] == ids[1] {
		t.Errorf("both projects got the same generated ID %q", ids[0])
	}
}

func TestAccGeneratedCreate_RefusesAnObjectWhoseTagTokenDiffers(t *testing.T) {
	fakeOnly(t, "it changes the existing network's create token through the fake")
	t.Parallel()
	c := newCLIRun(t)
	const marker = "acc-derived-tag-mismatch"
	c.addEnv("TF_VAR_create_token", marker)
	collection := generatedProjectPath + accProject + "/networking/networks"
	recorder, admitted := recordGeneratedCreates(t, c, collection)
	c.write(generatedCreateConfig(networkType, marker, generatedNetworkFabric, true))
	c.must("plan")
	id := killGeneratedCreate(t, c, recorder, admitted, collection)
	requireNoManagedState(t, c)
	awaitFakeState(t, collection+"/"+id, "active")
	if err := patchFake(collection+"/"+id, fmt.Sprintf(`{"tags":{%q:"another-create"}}`, createTokenKey)); err != nil {
		t.Fatal(err)
	}
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("retry with a different platform token exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "create with a different platform token", out, "already exists", "does not exactly match", setBackToken)
	requireNoManagedState(t, c)
	requireGeneratedCreatePosts(t, recorder, collection, http.StatusCreated)
	assertGeneratedObjects(t, collection, marker, []string{id})
}

// Without `id` or `create_token` the provider makes up a name, also for a
// replacement in either order. A create whose answer is lost is found again by
// that name in the same apply.
func TestAccGeneratedCreate_MakesUpAMissingName(t *testing.T) {
	fakeOnly(t, "it counts the creates the fake received")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		for _, mode := range []string{"delete-first", "create-first", "lost-answer"} {
			if tc.resource == peeringType && mode == "create-first" {
				continue // The platform allows one peering in each direction.
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				checkMadeUpName(t, tc, mode)
			})
		}
	}
}

func checkMadeUpName(t *testing.T, tc generatedCreateCase, mode string) {
	t.Helper()
	c := newCLIRun(t)
	marker := "acc-made-up-" + tc.name + "-" + mode
	tc = applyReplacementParent(tc, c, "made-up-"+mode)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields
	if mode == "create-first" {
		fields += "  lifecycle {\n    create_before_destroy = true\n  }\n"
	}
	if mode == "lost-answer" {
		loseFirstCreateAnswer(t, c, recorder.endpoint, tc.collection)
	}
	c.write(tc.parent + generatedCreateConfig(tc.resource, marker, fields, false))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	first := admitted.id(t)
	if !madeUpCreateIDPattern.MatchString(first) {
		t.Errorf("made up the ID %q, want %s", first, madeUpCreateIDPattern)
	}
	c.must("plan", "-detailed-exitcode")
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
	if mode == "lost-answer" {
		c.must("destroy", "-auto-approve")
		requireGoneFromFake(t, tc.collection+"/"+first)
		return
	}
	c.must("apply", "-auto-approve", "-replace="+tc.resource+".test")
	second := admitted.idAt(t, 1)
	if second == first {
		t.Errorf("the replacement reused the ID %q", first)
	}
	assertGeneratedObjects(t, tc.collection, marker, []string{second})
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireGoneFromFake(t, tc.collection+"/"+second)
}

// Nothing records a made-up name before the row is saved, so the next run can't
// find the object of a killed one. The guide says so. A `create_token` or an
// `id` protects against it, which other tests check.
func TestAccGeneratedCreate_AKilledCreateIsLostWithoutAToken(t *testing.T) {
	fakeOnly(t, "it kills Terraform after the fake admits a create")
	t.Parallel()
	const marker = "acc-made-up-killed"
	c := newCLIRun(t)
	collection := generatedProjectPath + accProject + "/networking/networks"
	recorder, admitted := recordGeneratedCreates(t, c, collection)
	c.write(generatedCreateConfig(networkType, marker, generatedNetworkFabric, false))
	lost := killGeneratedCreate(t, c, recorder, admitted, collection)
	requireNoManagedState(t, c)
	c.must("apply", "-auto-approve")
	assertGeneratedObjects(t, collection, marker, []string{lost, admitted.idAt(t, 1)})
	c.must("destroy", "-auto-approve")
	assertGeneratedObjects(t, collection, marker, []string{lost})
	// Nobody read the lost network, and the fake settles it only when read.
	for range 10 {
		sendFake(t, http.MethodGet, collection+"/"+lost, "")
	}
}

// requireGoneFromFake also passes if the destroy took the object's parent.
func requireGoneFromFake(t *testing.T, api string) {
	t.Helper()
	if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
		t.Errorf("%s reads HTTP %d, %v, want it gone", api, status, err)
	}
}

// loseFirstCreateAnswer answers the first create with a 502 after upstream took it.
func loseFirstCreateAnswer(t *testing.T, c *cliRun, upstream, collection string) {
	t.Helper()
	var lost atomic.Bool
	proxyClusterRequestsTo(t, c, upstream, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == collection && lost.CompareAndSwap(false, true) {
			return rewriteResponse(resp, http.StatusBadGateway, map[string]any{})
		}
		return nil
	}, nil)
}

// Another workspace can have a webhook with the same URL and events. The plan
// warns, and the apply creates a second one. The destroy removes only that one.
func TestAccGeneratedCreate_CreatesBesideAnIdenticalWebhook(t *testing.T) {
	fakeOnly(t, "it seeds the webhook of another workspace")
	t.Parallel()
	c := newCLIRun(t)
	const name = "acc-generated-webhook-twin"
	const ready = "io.k0rdent.cluster.ready.v1"
	const deleted = "io.k0rdent.cluster.deleted.v1"
	url := webhookURL(name)
	status, body := sendFake(t, http.MethodPost, generatedWebhooks,
		fmt.Sprintf(`{"url":%q,"event_types":[%q,%q]}`, url, deleted, ready))
	if status != http.StatusCreated {
		t.Fatalf("seed webhook: HTTP %d", status)
	}
	var existing struct{ ID string }
	if err := json.Unmarshal(body, &existing); err != nil || existing.ID == "" {
		t.Fatalf("decode seeded webhook ID: %v", err)
	}
	t.Cleanup(func() { removeGeneratedCreateFixture(t, generatedWebhooks+"/"+existing.ID) })
	recorder, _ := recordGeneratedCreates(t, c, generatedWebhooks)
	config := webhookConfigFixedSecret(url, []string{ready, deleted}, name)
	c.write(config)
	mustSay(t, "plan beside an identical webhook", c.must("plan"), "Warning: A webhook subscription already has this URL and event types",
		"apply makes another subscription", adoptLine(existing.ID))
	c.must("apply", "-auto-approve")
	requireGeneratedCreatePosts(t, recorder, generatedWebhooks, http.StatusCreated)
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	second := reviewWebhookID(t, c)
	c.must("destroy", "-auto-approve")
	if left := webhookIDsAt(t, url); second == existing.ID || !slices.Equal(left, []string{existing.ID}) {
		t.Fatalf("made %s beside %s, and the destroy left %v", second, existing.ID, left)
	}

	c.write(inLast(config, "  "+adoptLine(existing.ID)+"\n"))
	c.must("apply", "-auto-approve")
	mustSay(t, "state after the takeover", c.must("state", "show", "-no-color", webhookType+".test"), existing.ID)
	c.step("plan after the takeover", 0, "No changes", "plan", "-detailed-exitcode")
	requireGeneratedCreatePosts(t, recorder, generatedWebhooks, http.StatusCreated)
}

// webhookIDsAt lists the subscriptions that the fake has for a URL.
func webhookIDsAt(t *testing.T, url string) []string {
	t.Helper()
	status, body, err := readFakeStore(generatedWebhooks)
	if err != nil || status != http.StatusOK {
		t.Fatalf("list the webhooks: HTTP %d, %v", status, err)
	}
	var page struct{ Subscriptions []struct{ ID, URL string } }
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range page.Subscriptions {
		if row.URL == url {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

func TestAccGeneratedCreate_KeepsAnExistingRandomID(t *testing.T) {
	fakeOnly(t, "it checks an existing token-free ID in state")
	t.Parallel()
	const marker = "acc-derived-upgrade-random"
	c := newCLIRun(t)
	collection := generatedProjectPath + accProject + "/networking/networks"
	recorder, admitted := recordGeneratedCreates(t, c, collection)
	withoutID := generatedCreateConfig(networkType, marker, generatedNetworkFabric, false)
	if previous := os.Getenv("TF_ACC_R6_PREVIOUS_PROVIDER_DIR"); previous != "" {
		writeFile(t, c.rc, devOverridesRC(t, previous))
		c.write(withoutID)
	} else {
		// v0.1.0 made such an ID up. This version makes up longer ones.
		c.write(generatedCreateConfig(networkType, marker, "  id = \"tf-0a1b2c3d4e5f6071\"\n"+generatedNetworkFabric, false))
	}
	c.must("apply", "-auto-approve")
	id := admitted.id(t)
	writeFile(t, c.rc, devOverridesRC(t, builtProvider(t)))
	c.write(withoutID)
	c.must("plan", "-detailed-exitcode")

	c.addEnv("TF_VAR_create_token", marker)
	c.write(generatedCreateConfig(networkType, marker, generatedNetworkFabric, true))
	c.must("plan", "-detailed-exitcode")
	out := c.must("state", "show", networkAddr)
	mustSay(t, "state with an added token", out, `id = "`+id+`"`)
	requireGeneratedCreatePosts(t, recorder, collection, http.StatusCreated)
	assertGeneratedObjects(t, collection, marker, []string{id})
}

// generatedCreates observes only creates from this CLI. Other acceptance
// cases can use the same fake collection without affecting its assertions.
type generatedCreates struct {
	recorder *pipelineRecorder
	ids      []string
}

func recordGeneratedCreates(t *testing.T, c *cliRun, collection string) (*pipelineRecorder, *generatedCreates) {
	t.Helper()
	recorder := newPipelineRecorder(t, endpoint)
	admitted := &generatedCreates{recorder: recorder}
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	recorder.setResponseEdit(func(resp *http.Response) error {
		if !pipelineResponseIs(resp, http.MethodPost, collection, http.StatusCreated) {
			return nil
		}
		return editPipelineResponseBody(resp, func(body map[string]any) {
			if id, ok := body["id"].(string); ok {
				admitted.ids = append(admitted.ids, id)
			}
		})
	})
	t.Cleanup(func() {
		admitted.recorder.mu.Lock()
		ids := slices.Clone(admitted.ids)
		admitted.recorder.mu.Unlock()
		for _, id := range ids {
			removeGeneratedCreateFixture(t, collection+"/"+id)
		}
	})
	return recorder, admitted
}

func (a *generatedCreates) id(t *testing.T) string {
	t.Helper()
	return a.idAt(t, 0)
}

func (a *generatedCreates) idAt(t *testing.T, index int) string {
	t.Helper()
	a.recorder.mu.Lock()
	defer a.recorder.mu.Unlock()
	if index >= len(a.ids) || !derivedCreateIDPattern.MatchString(a.ids[index]) && !madeUpCreateIDPattern.MatchString(a.ids[index]) {
		t.Fatalf("accepted creates produced IDs %v, want a generated ID at index %d", a.ids, index)
	}
	return a.ids[index]
}

func killGeneratedCreate(t *testing.T, c *cliRun, recorder *pipelineRecorder, admitted *generatedCreates, collection string) string {
	t.Helper()
	gate := recorder.holdAcceptedWrite(t, http.MethodPost, collection)
	killClaimApply(t, c, gate.accepted, gate.release)
	return admitted.id(t)
}

func requireGeneratedCreatePosts(t *testing.T, recorder *pipelineRecorder, collection string, want ...int) {
	t.Helper()
	var statuses []int
	for _, row := range recorder.snapshot() {
		if row.method == http.MethodPost && row.path == collection {
			statuses = append(statuses, row.status)
		}
	}
	if !slices.Equal(statuses, want) {
		t.Fatalf("POSTs to %s answered %v, want %v", collection, statuses, want)
	}
}

func assertGeneratedObjects(t *testing.T, collection, marker string, want []string) {
	t.Helper()
	status, body, err := readFakeStore(collection + "?limit=500")
	if err != nil || status != http.StatusOK {
		t.Fatalf("list fixture objects under %s: HTTP %d, %v", collection, status, err)
	}
	var page map[string]json.RawMessage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, field := range page {
		var rows []struct{ ID, DisplayName string }
		if json.Unmarshal(field, &rows) != nil {
			continue
		}
		for _, row := range rows {
			if strings.HasPrefix(row.DisplayName, marker) {
				ids = append(ids, row.ID)
			}
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, slices.Sorted(slices.Values(want))) {
		t.Fatalf("fixture %q has objects %v, want %v", marker, ids, want)
	}
}

func removeGeneratedCreateFixture(t *testing.T, api string) {
	t.Helper()
	deleteFakeFixture(t, api)
}
