package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

type taintedKind struct {
	typ, config, path string
	// importID recovers a row that lost its UID.
	importID string
}

func (k taintedKind) address() string { return k.typ + ".test" }

// taintedKinds has a row for every resource type. The configurations that
// can carry a create token do, because its receipt is part of what a delete
// checks.
func taintedKinds(p string) []taintedKind {
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject
	peerVPC := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	pool := "/v1/regions/" + accRegion + "/networking/address-pools/" + accAddressPool
	untimed := func(config string) string { return strings.Replace(config, `create = "1s"`, `create = "60s"`, 1) }
	return []taintedKind{
		{typ: clusterType, path: scope + "/compute/clusters/" + p + "-cluster", importID: scopedImport(p + "-cluster"),
			config: untimed(taintedObject(clusterType, p+"-cluster", "plain"))},
		{typ: instanceGroupType, path: scope + "/compute/instance-groups/" + p + "-ig", importID: scopedImport(p + "-ig"),
			config: untimed(taintedObject(instanceGroupType, p+"-ig", "plain"))},
		{typ: fileStoreType, path: scope + "/storage/file-stores/" + p + "-store", importID: scopedImport(p + "-store"), config: fmt.Sprintf(`
resource %q "test" {
  id            = %q
  share_type    = "general"
  capacity_gib  = 10
  allow_replace = true
}
`, fileStoreType, p+"-store")},
		{typ: networkType, path: scope + "/networking/networks/" + p + "-network", importID: scopedImport(p + "-network"), config: fmt.Sprintf(`
resource %q "test" {
  id           = %q
  create_token = %q
  evpn         = { service_type = "l3vpn", vlan_id = "auto" }
}
`, networkType, p+"-network", p+"-token")},
		{typ: subnetType, path: scope + "/networking/networks/" + p + "-parent/subnets/" + p + "-subnet",
			importID: scopedImport(p+"-parent") + "/" + p + "-subnet", config: fmt.Sprintf(`
resource %q "parent" {
  id   = %q
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
resource %q "test" {
  id            = %q
  network       = %s.parent.id
  address_pool  = %q
  prefix_length = 24
}
`, networkType, p+"-parent", subnetType, p+"-subnet", networkType, pool)},
		{typ: peeringType, path: scope + "/networking/vpcs/vpc-" + p + "-owner/peerings/" + p + "-peering",
			importID: scopedImport("vpc-"+p+"-owner") + "/" + p + "-peering",
			config:   peeringConfig(p+"-owner", p+"-peering", peerVPC)},
		{typ: securityGroupType, path: scope + "/networking/security-groups/" + p + "-group", importID: scopedImport(p + "-group"), config: fmt.Sprintf(`
resource %q "test" {
  id           = %q
  create_token = %q
}
`, securityGroupType, p+"-group", p+"-token")},
		{typ: projectType, path: "/v1/regions/global/organizations/" + accOrg + "/projects/" + p + "-project", importID: accOrg + "/" + p + "-project", config: fmt.Sprintf(`
resource %q "test" {
  id              = %q
  organization_id = %q
  region          = %q
  allow_replace   = true
}
`, projectType, p+"-project", accOrg, accRegion)},
		{typ: vpcBindingType, importID: scopedImport("vpc-" + p + "-bound"),
			config: vpcBindingConfig(p+"-bound", p+"-bound-sg", true)},
		{typ: webhookType, config: fmt.Sprintf(`
resource %q "test" {
  url               = "https://hooks.example.com/%s"
  event_types       = ["ai.k0rdent.compute.cluster.created"]
  secret_wo         = sha256("acc-tainted")
  secret_wo_version = "1"
}
`, webhookType, p)},
	}
}

func eachTaintedKind(t *testing.T, p string, kinds func(taintedKind) bool, run func(*testing.T, *cliRun, taintedKind)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, k := range taintedKinds(p) {
		if kinds != nil && !kinds(k) {
			continue
		}
		t.Run(shortKind(k.typ), func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.write(k.config)
			run(t, c, k)
		})
	}
}

// A new resource type fails here until it has a row above.
func TestTaintedKindsCoverEveryResource(t *testing.T) {
	t.Parallel()
	docs, err := filepath.Glob("../../docs/resources/*.md")
	if err != nil || len(docs) == 0 {
		t.Fatalf("no resource docs: %v", err)
	}
	var want, got []string
	for _, doc := range docs {
		want = append(want, strings.TrimSuffix(filepath.Base(doc), ".md"))
	}
	for _, k := range taintedKinds("x") {
		got = append(got, strings.TrimPrefix(k.typ, provider.ResourceName("")))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("tainted rows cover %v, the provider has %v", got, want)
	}
}

// Terraform plans a tainted object with a null prior and no private data, so
// the delete half of its replacement has only the row's attributes.
func TestAccTaintedReplacement_AppliesThenDestroys(t *testing.T) {
	t.Parallel()
	eachTaintedKind(t, "acc-tr", nil, func(t *testing.T, c *cliRun, k taintedKind) {
		c.must("apply", "-auto-approve")
		for _, args := range [][]string{{"apply", "-auto-approve"}, {"apply", "-auto-approve", "-refresh=false"}} {
			before := ""
			if k.path != "" {
				before = fakeUID(t, k.path)
			}
			c.must("taint", k.address())
			c.must(args...)
			if k.path != "" && fakeUID(t, k.path) == before {
				t.Errorf("%v kept the tainted object", args)
			}
		}
		c.must("taint", k.address())
		c.must("destroy", "-auto-approve", "-refresh=false")
	})
}

// holdsUID leaves out the webhook subscription, whose server-assigned ID is
// never reused.
func holdsUID(k taintedKind) bool { return k.typ != webhookType }

// dropOwnershipAttributes makes the row one v0.1.0 wrote. It kept the UID in
// private data alone.
func dropOwnershipAttributes(t *testing.T, c *cliRun, address string) {
	t.Helper()
	editStateRow(t, c, address, func(row map[string]json.RawMessage) {
		delete(row, "uid")
		delete(row, "create_receipt_digest")
		delete(row, "create_token_digest")
	})
}

// editStateRow rewrites the attributes of one row in the local state file.
func editStateRow(t *testing.T, c *cliRun, address string, edit func(attributes map[string]json.RawMessage)) {
	t.Helper()
	editStateInstance(t, c, address, func(instance map[string]json.RawMessage) {
		var attributes map[string]json.RawMessage
		if err := json.Unmarshal(instance["attributes"], &attributes); err != nil {
			t.Fatal(err)
		}
		edit(attributes)
		instance["attributes"] = mustJSON(t, attributes)
	})
}

// editStateInstance rewrites one row in the local state file.
func editStateInstance(t *testing.T, c *cliRun, address string, edit func(instance map[string]json.RawMessage)) {
	t.Helper()
	file := filepath.Join(c.dir, "terraform.tfstate")
	raw, err := os.ReadFile(file) //nolint:gosec // The test's own directory.
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	var resources []map[string]json.RawMessage
	decode := func(from []byte, to any) {
		t.Helper()
		if err := json.Unmarshal(from, to); err != nil {
			t.Fatal(err)
		}
	}
	encode := func(from any) json.RawMessage {
		t.Helper()
		out, err := json.Marshal(from)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	decode(raw, &state)
	decode(state["resources"], &resources)
	for _, row := range resources {
		var typ, name string
		decode(row["type"], &typ)
		decode(row["name"], &name)
		if typ+"."+name != address {
			continue
		}
		var instances []map[string]json.RawMessage
		decode(row["instances"], &instances)
		edit(instances[0])
		row["instances"] = encode(instances)
	}
	state["resources"] = encode(resources)
	writeFile(t, file, string(encode(state)))
}

func TestAccTaintedReplacement_RowWithoutTheUIDAttribute(t *testing.T) {
	t.Parallel()
	eachTaintedKind(t, "acc-tu", holdsUID, func(t *testing.T, c *cliRun, k taintedKind) {
		c.must("apply", "-auto-approve")
		dropOwnershipAttributes(t, c, k.address())
		for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
			if out := c.must("plan", refresh); !strings.Contains(out, "No changes.") {
				t.Errorf("the plan %s of a row from v0.1.0 isn't empty:\n%s", refresh, out)
			}
		}
		c.must("taint", k.address())
		c.must("apply", "-auto-approve")
		c.must("destroy", "-auto-approve")
	})
}

// Something else deletes the object and makes another under the same ID. The
// row's UID no longer matches, so neither half may touch the other object.
func TestAccTaintedReplacement_LeavesAReusedIDAlone(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{
		networkType:       `{"id":%q,"type":"infiniband","infiniband":{"partition":"other"}}`,
		securityGroupType: `{"id":%q}`,
		fileStoreType:     `{"id":%q,"shareType":"general","capacityGiB":10}`,
	}
	reusable := func(k taintedKind) bool { return bodies[k.typ] != "" }
	eachTaintedKind(t, "acc-ti", reusable, func(t *testing.T, c *cliRun, k taintedKind) {
		c.must("apply", "-auto-approve")
		c.must("taint", k.address())
		removeInterruptedReplacementFromFake(t, k.path)
		collection, id := path.Split(k.path)
		if err := postFake(strings.TrimSuffix(collection, "/"), fmt.Sprintf(bodies[k.typ], id)); err != nil {
			t.Fatal(err)
		}
		other := fakeUID(t, k.path)
		t.Cleanup(func() { removeInterruptedReplacementFromFake(t, k.path) })
		out, ok := c.run("apply", "-auto-approve", "-refresh=false")
		if ok {
			t.Errorf("the replacement took over another object's ID:\n%s", out)
		}
		status, body, err := readFake(k.path)
		if err != nil || status != http.StatusOK || strings.Contains(string(body), `"deleting"`) || fakeUID(t, k.path) != other {
			t.Errorf("the replacement touched the other object: %d %v %s", status, err, body)
		}
	})
}

// inLast adds lines to the configuration's last resource, the one under test.
func inLast(config, lines string) string {
	end := strings.LastIndex(config, "}\n")
	return formatHCL(config[:end] + lines + config[end:])
}

func onlyKinds(types ...string) func(taintedKind) bool {
	return func(k taintedKind) bool { return slices.Contains(types, k.typ) }
}

// The everyday way to a tainted row: the create's wait runs out.
func TestAccTaintedReplacement_AfterACreateTimesOut(t *testing.T) {
	t.Parallel()
	waits := onlyKinds(networkType, fileStoreType, securityGroupType, subnetType)
	eachTaintedKind(t, "acc-tt", waits, func(t *testing.T, c *cliRun, k taintedKind) {
		slow := inLast(k.config, fmt.Sprintf("  display_name = %q\n  timeouts { create = \"1s\" }\n", createsSlowly))
		c.write(slow)
		if out, ok := c.run("apply", "-auto-approve"); ok {
			t.Fatalf("the create didn't time out:\n%s", out)
		}
		before := fakeUID(t, k.path)
		c.write(k.config)
		c.must("apply", "-auto-approve")
		if fakeUID(t, k.path) == before {
			t.Error("the apply kept the object whose create timed out")
		}
		c.must("destroy", "-auto-approve")
	})
}

// The delete half stops, so the row goes back to state. It has to keep the
// UID, or no later delete can confirm the object.
func TestAccTaintedReplacement_RetriesADeleteThatTimedOut(t *testing.T) {
	t.Parallel()
	waits := onlyKinds(networkType, fileStoreType, securityGroupType, subnetType, peeringType, clusterType, instanceGroupType)
	for _, retry := range []string{"apply", "destroy"} {
		t.Run(retry, func(t *testing.T) {
			t.Parallel()
			eachTaintedKind(t, "acc-td-"+retry, waits, func(t *testing.T, c *cliRun, k taintedKind) {
				config := strings.Replace(k.config, `create = "60s"`, `delete = "3s"`, 1)
				if config == k.config {
					config = inLast(config, "  timeouts { delete = \"3s\" }\n")
				}
				release := holdDeletingResponse(t, c, k.path)
				c.write(config)
				c.must("apply", "-auto-approve")
				c.must("taint", k.address())
				if out, ok := c.run("apply", "-auto-approve"); ok {
					t.Fatalf("the delete didn't time out:\n%s", out)
				}
				release(true)
				c.write(strings.Replace(config, `delete = "3s"`, `delete = "60s"`, 1))
				c.must(retry, "-auto-approve")
				c.must("destroy", "-auto-approve")
			})
		})
	}
}

// Create-before-destroy with an unchanged create token claims the same
// object. The old row's delete has to see the new receipt and leave it.
func TestAccTaintedReplacement_CreateBeforeDestroy(t *testing.T) {
	t.Parallel()
	claims := onlyKinds(networkType, securityGroupType)
	eachTaintedKind(t, "acc-tc", claims, func(t *testing.T, c *cliRun, k taintedKind) {
		config := inLast(k.config, "  lifecycle { create_before_destroy = true }\n")
		c.write(config)
		c.must("apply", "-auto-approve")
		claimed := fakeUID(t, k.path)
		c.must("taint", k.address())
		mustSay(t, "the claim", c.must("apply", "-auto-approve"), "The replacement adopted the same object")
		if status, body, err := readFake(k.path); err != nil || status != http.StatusOK || fakeUID(t, k.path) != claimed {
			t.Errorf("the claimed object is gone: %d %v %s", status, err, body)
		}

		id := fmt.Sprintf("  id           = %q\n", path.Base(k.path))
		fresh := strings.Replace(config, id, "", 1)
		fresh = strings.Replace(fresh, "acc-tc-token", "acc-tc-second", 1)
		if fresh == config {
			t.Fatal("the configuration kept its ID and token")
		}
		c.write(fresh)
		c.must("taint", k.address())
		c.must("apply", "-auto-approve")
		if status, _, err := readFake(k.path); err != nil || status != http.StatusNotFound {
			t.Errorf("the replaced object is still there: %d %v", status, err)
		}
		c.must("destroy", "-auto-approve")
	})
}

// derivesID leaves out clusters and instance groups, which need an explicit
// ID, and the binding and webhook subscription, which have no create token.
func derivesID(k taintedKind) bool {
	return onlyKinds(networkType, securityGroupType, fileStoreType, subnetType, peeringType, projectType)(k)
}

const derivedToken = "acc-tg-token"

// derivedConfig drops the ID of the resource under test and gives it a create
// token to derive one from.
func derivedConfig(k taintedKind) string {
	id := regexp.MustCompile(`(?m)^  id +=.*\n`)
	all := id.FindAllStringIndex(k.config, -1)
	at := all[len(all)-1]
	config := k.config[:at[0]] + k.config[at[1]:]
	token := regexp.MustCompile(`(?m)^  create_token +=.*\n`)
	return inLast(token.ReplaceAllString(config, ""), fmt.Sprintf("  create_token = %q\n", derivedToken))
}

// A replacement under the same create token deletes the tainted object and makes
// a new one with the same derived ID. A new token gives the new object another ID.
func TestAccTaintedReplacement_DerivedID(t *testing.T) {
	t.Parallel()
	eachTaintedKind(t, "acc-tg", derivesID, func(t *testing.T, c *cliRun, k taintedKind) {
		config := derivedConfig(k)
		c.write(config)
		c.must("apply", "-auto-approve")
		first := c.cliInstance(k.address()).Attributes
		c.must("taint", k.address())
		c.step("replace under the same token", 0, "1 added, 0 changed, 1 destroyed", "apply", "-auto-approve")
		same := c.cliInstance(k.address()).Attributes
		object := path.Dir(k.path) + "/"
		if same.ID != first.ID || same.UID == first.UID || fakeUID(t, object+first.ID) != same.UID {
			t.Errorf("the replacement holds %s with uid %s, and it was %s with uid %s", same.ID, same.UID, first.ID, first.UID)
		}
		c.step("plan after the replacement", 0, "No changes", "plan", "-detailed-exitcode")

		c.must("taint", k.address())
		c.write(strings.Replace(config, "acc-tg-token", "acc-tg-second", 1))
		c.must("apply", "-auto-approve")
		other := c.cliInstance(k.address()).Attributes
		if other.ID == first.ID || fakeUID(t, object+other.ID) != other.UID {
			t.Errorf("the second token gave %s with uid %s", other.ID, other.UID)
		}
		awaitFakeGone(t, object+first.ID)
		c.must("taint", k.address())
		c.must("destroy", "-auto-approve")
		awaitFakeGone(t, object+other.ID)
	})
}

// Rows the published v0.1.0 wrote, not an edited state.
func TestAccTaintedReplacement_UpgradeFromV010(t *testing.T) {
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, "seeds its objects on the fake")
	t.Setenv("TF_CLI_CONFIG_FILE", mirrorRelease(t, "0.1.0"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	token := regexp.MustCompile(`(?m)^  create_token .*\n`)
	for _, k := range taintedKinds("acc-tv") {
		if !onlyKinds(networkType, subnetType, securityGroupType, fileStoreType, peeringType, projectType, vpcBindingType)(k) {
			continue
		}
		t.Run(shortKind(k.typ), func(t *testing.T) {
			dir := t.TempDir()
			w := walkthroughDir{t: t, name: t.Name(), dir: dir}
			main := filepath.Join(dir, "main.tf")
			config := token.ReplaceAllString(k.config, "")
			writeFile(t, main, requirePrevious("0.1.0")+config)
			w.run("init", "-input=false")
			w.run("apply", "-auto-approve", "-input=false")
			writeFile(t, main, requirePrevious(candidateVersion)+config)
			w.run("init", "-upgrade", "-input=false")
			mustSay(t, "the plan with no refresh", w.run("plan", "-refresh=false", "-input=false"), "No changes.")
			mustSay(t, "the plan", w.run("plan", "-input=false"), "No changes.")
			w.run("taint", k.address())
			w.run("apply", "-auto-approve", "-input=false")
			w.run("destroy", "-auto-approve", "-input=false")
		})
	}
}

// With no refresh there is nothing to confirm the object with, so the apply
// has to stop, and its steps have to work.
func TestAccTaintedReplacement_LostUIDIsRefusedThenImported(t *testing.T) {
	t.Parallel()
	eachTaintedKind(t, "acc-tl", holdsUID, func(t *testing.T, c *cliRun, k taintedKind) {
		c.must("apply", "-auto-approve")
		dropOwnershipAttributes(t, c, k.address())
		editStateInstance(t, c, k.address(), func(instance map[string]json.RawMessage) {
			delete(instance, "private")
		})
		c.must("taint", k.address())
		out, ok := c.run("apply", "-auto-approve", "-refresh=false")
		if ok {
			t.Fatalf("the replacement deleted an object no UID confirms:\n%s", out)
		}
		mustSay(t, "the refusal", out, "terraform state rm <address>", "terraform import <address>")
		if out, ok = c.run("destroy", "-auto-approve"); ok {
			t.Fatalf("the destroy deleted an object no UID confirms:\n%s", out)
		}
		if k.path != "" {
			if status, _, err := readFake(k.path); err != nil || status != http.StatusOK {
				t.Errorf("the object is gone after the refusals: %d %v", status, err)
			}
		}
		c.must("state", "rm", k.address())
		c.must("import", k.address(), k.importID)
		c.must("taint", k.address())
		c.must("apply", "-auto-approve")
		c.must("destroy", "-auto-approve")
	})
}
