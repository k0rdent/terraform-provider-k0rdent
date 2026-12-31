package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"
)

// A network, subnet or security group the platform made for a cluster,
// imported into a configuration, through the real CLI:
//
//  1. an update that sends nothing applies with no write to it
//  2. the provider's default_tags aren't applied to it, and the plan warns
//  3. a change to each attribute its update sends, or a replacement, fails
//     the plan and names the attribute
//  4. with a rename configured, `terraform destroy` fails too, while
//     `terraform destroy -refresh=false` removes it from state with no write
//  5. `terraform apply -replace` fails the plan, and state keeps the object
func TestAccPlatformOwned_Object(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const sgRules = `
ingress {
  name = "intra-vpc-0"
  action = "permit"
  protocol = "any"
  source_prefix = "10.90.0.0/24"
  destination_prefix = "10.90.0.0/24"
}
egress {
  name = "intra-vpc-egress-0"
  action = "permit"
  protocol = "any"
  source_prefix = "0.0.0.0/0"
  destination_prefix = "10.90.0.0/24"
}`
	rule := func(kind string) string {
		return kind + ` {
  name = "ssh"
  action = "permit"
  protocol = "tcp"
  source_prefix = "0.0.0.0/0"
  destination_prefix = "10.90.0.0/24"
  destination_port_range = "22"
}`
	}
	type edit struct{ name, value string }
	attrs := []edit{{"description", `"edited"`}, {"tags", `{ a = "b" }`}}
	for _, tc := range []struct {
		kind, cluster, resourceType string
		// id is "" for the default group, whose id is random. under is the
		// path to it, and importUnder the import id, both without the id.
		id, under, importUnder string
		// attrs and blocks are as the platform holds the object, and noSend
		// an update that sends nothing.
		attrs          map[string]string
		blocks, noSend string
		// edits each change one attribute the update sends. The loop adds a
		// `display_name` rename after them. One whose value starts with its
		// name is a block to add.
		edits []edit
	}{
		{"network", "acc-owned-obj-net", networkType, "vpc-acc-owned-obj-net-net", "networks/", accRegion + "/" + accProject + "/",
			map[string]string{"display_name": `"cluster network"`, "evpn": `{ service_type = "l2vpn", vlan_id = "4002" }`},
			"", `timeouts { update = "5m" }`, attrs},
		// Its first apply after the import records `allocate_gateway`.
		{"subnet", "acc-owned-obj-sub", subnetType, "vpc-acc-owned-obj-sub-net-sub",
			"networks/vpc-acc-owned-obj-sub-net/subnets/", accRegion + "/" + accProject + "/vpc-acc-owned-obj-sub-net/",
			map[string]string{"display_name": `"cluster subnet"`, "network": `"vpc-acc-owned-obj-sub-net"`,
				"address_pool": `"pool-routable"`, "prefix_length": "24"}, "", "", nil},
		{"security group", "acc-owned-obj-sg", securityGroupType, "", "security-groups/", accRegion + "/" + accProject + "/",
			map[string]string{"display_name": `"Default (vpc-acc-owned-obj-sg)"`}, sgRules, `timeouts { update = "5m" }`,
			append(attrs, edit{"ingress", rule("ingress")}, edit{"egress", rule("egress")})},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.write(clusterConfig(tc.cluster, 1))
			if out, ok := c.run("apply", "-auto-approve"); !ok {
				t.Fatalf("the cluster's create failed:\n%s", out)
			}
			t.Cleanup(func() { c.run("destroy", "-auto-approve", "-refresh=false") })
			id, held := tc.id, maps.Clone(tc.attrs)
			if id == "" {
				id = defaultGroupID(t, tc.cluster)
				held["description"] = fmt.Sprintf("%q", storedDescription(t, id))
			}
			path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/" + tc.under + id
			config := func(e edit, extra string) string {
				set, blocks := maps.Clone(held), tc.blocks
				if strings.HasPrefix(e.value, e.name) {
					blocks += "\n" + e.value
				} else if e.name != "" {
					set[e.name] = e.value
				}
				var b strings.Builder
				for _, k := range slices.Sorted(maps.Keys(set)) {
					fmt.Fprintf(&b, "%s = %s\n", k, set[k])
				}
				adopted := fmt.Sprintf("resource %q \"adopted\" {\n%s%s\n%s\n}\n",
					tc.resourceType, b.String(), blocks, extra)
				return clusterConfig(tc.cluster, 1) + string(hclwrite.Format([]byte(adopted)))
			}
			c.write(config(edit{}, ""))
			if out, ok := c.run("import", tc.resourceType+".adopted", tc.importUnder+id); !ok {
				t.Fatalf("the import failed:\n%s", out)
			}
			writes := countWrites(t, path)

			// A forced replacement must not turn an import into a new tenant
			// object when Core plans the create without the prior state.
			c.write(config(edit{}, tc.noSend))
			addr := tc.resourceType + ".adopted"
			switch tc.kind {
			case "security group":
				mustSay(t, "imported default group", c.must("state", "show", addr), "owner_kind", `"vpc"`)
			case "subnet":
				mustSay(t, "imported subnet", c.must("state", "show", addr), "cluster_id", fmt.Sprintf("%q", tc.cluster))
			}
			replaced, replaceCode := c.runCode("apply", "-auto-approve", "-replace="+addr)
			if replaceCode != 1 || strings.Contains(replaced, "Stopped tracking") {
				t.Fatalf("replacement without id exited %d, want refusal before apply:\n%s", replaceCode, replaced)
			}
			mustSay(t, "replacement without id", replaced, "owned by the platform", id)
			mustSay(t, "retained import", c.must("state", "show", addr), id)
			held["id"] = fmt.Sprintf("%q", id)

			c.write(config(edit{}, tc.noSend))
			if out, ok := c.run("apply", "-auto-approve"); !ok || strings.Contains(out, "owned by the platform") ||
				strings.Contains(out, "the platform owns") {
				t.Errorf("an update that sends nothing was refused or warned:\n%s", out)
			}
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
				t.Errorf("the plan after it exited %d, want 0:\n%s", code, out)
			}

			replaced, replaceCode = c.runCode("apply", "-auto-approve", "-replace="+addr)
			if replaceCode != 1 || strings.Contains(replaced, "Stopped tracking") {
				t.Errorf("terraform apply -replace exited %d, want 1 with nothing applied:\n%s", replaceCode, replaced)
			}
			mustSay(t, "terraform apply -replace", replaced,
				fmt.Sprintf("Error: The %s %q is owned by the platform", tc.kind, id),
				"terraform import '<address>' "+tc.importUnder+id)
			if listed, ok := c.run("state", "list", addr); !ok || strings.TrimSpace(listed) != addr {
				t.Errorf("state doesn't hold %s after the refused -replace:\n%s", addr, listed)
			}
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
				t.Errorf("the plan after the refused -replace exited %d, want 0:\n%s", code, out)
			}

			if tc.kind != "subnet" {
				c.write(config(edit{}, tc.noSend) + withDefaultTags(`{ team = "ml" }`))
				out, ok := c.run("apply", "-auto-approve")
				if !ok || strings.Contains(out, "adopted will be updated") {
					t.Errorf("default_tags failed or updated the %s:\n%s", tc.kind, out)
				}
				mustSay(t, "the default_tags apply", out,
					"Warning: The provider's default_tags aren't applied to a "+tc.kind+" the platform owns")
			}
			if n := countWrites(t, path); n != writes {
				t.Errorf("the applies sent %d writes to the %s, want none", n-writes, tc.kind)
			}

			for _, e := range append(tc.edits, edit{"display_name", `"renamed by the tenant"`}) {
				c.write(config(e, tc.noSend))
				out, code := c.runCode("plan")
				if code != 1 || strings.Contains(out, "default_tags aren't applied") {
					t.Errorf("the plan changing %s exited %d, want 1 with no default_tags warning:\n%s", e.name, code, out)
				}
				mustSay(t, "the plan changing "+e.name, out,
					"Error: This object is owned by the platform, not by the tenant",
					"This plan would change `"+e.name+"`", "undo that change")
			}
			if tc.edits != nil {
				c.write(config(edit{"description", "\"edited\"\ntags = { a = \"b\" }"}, tc.noSend))
				out, _ := c.runCode("plan")
				mustSay(t, "the plan changing two", out, "This plan would change `description` and `tags`",
					"undo those changes")
			}
			out, code := c.runCode("destroy", "-auto-approve")
			if code != 1 {
				t.Errorf("terraform destroy exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "terraform destroy", out, "Error: This object is owned by the platform, not by the tenant",
				"run `terraform destroy -refresh=false` instead")
			out, code = c.runCode("destroy", "-auto-approve", "-refresh=false")
			if code != 0 {
				t.Fatalf("the destroy exited %d, want 0:\n%s", code, out)
			}
			mustSay(t, "the destroy", out, "Stopped tracking a platform-owned object rather than deleting it",
				"Destroy complete! Resources: 2 destroyed.")
			if n := countWrites(t, path); n != writes {
				t.Errorf("the destroy sent %d writes to the %s, want none", n-writes, tc.kind)
			}
		})
	}
}

// countWrites is how many writes the fake has served on path.
func countWrites(t *testing.T, path string) int {
	t.Helper()
	total := 0
	for _, m := range []string{http.MethodPatch, http.MethodPut, http.MethodPost, http.MethodDelete} {
		n, err := fakeServed(m, path)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	return total
}

// readStored reads one object from the fake's store into into.
func readStored(t *testing.T, path string, into any) {
	t.Helper()
	status, body, err := readFakeStore(path)
	if err != nil || status != http.StatusOK || json.Unmarshal(body, into) != nil {
		t.Fatalf("reading %s: %d %v %s", path, status, err, body)
	}
}

// defaultGroupID reads the id of the cluster's VPC's default security group,
// which the platform generates.
func defaultGroupID(t *testing.T, cluster string) string {
	t.Helper()
	var v struct {
		SecurityGroups []string `json:"securityGroups"`
	}
	readStored(t, "/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/vpcs/vpc-"+cluster, &v)
	if len(v.SecurityGroups) != 1 {
		t.Fatalf("the VPC has groups %v, want one", v.SecurityGroups)
	}
	return v.SecurityGroups[0]
}

// storedDescription is the description the platform gave a security group.
func storedDescription(t *testing.T, id string) string {
	t.Helper()
	var g struct {
		Description string `json:"description"`
	}
	readStored(t, "/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/security-groups/"+id, &g)
	return g.Description
}

func TestPlatformOwnedNetworkRealModeSkipsBeforeApply(t *testing.T) {
	t.Parallel()
	if os.Getenv("PLATFORM_OWNED_REAL_CHILD") == "1" {
		realAPI = true
		TestAccPlatformOwned_NetworkNotInStateIsRefused(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPlatformOwnedNetworkRealModeSkipsBeforeApply$", "-test.v")
	cmd.Env = append(quietEnviron(), "PLATFORM_OWNED_REAL_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real-mode platform-owned network test didn't skip before setup: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "fake only: the platform names its own VPC") {
		t.Fatalf("real-mode platform-owned network test skipped for the wrong reason or ran setup:\n%s", out)
	}
}

func TestPlatformOwnedCleanupFailure(t *testing.T) {
	if os.Getenv("PLATFORM_OWNED_CLEANUP_CHILD") == "1" {
		c := &cliRun{t: t, terraform: os.Getenv("PLATFORM_OWNED_STUB"), dir: t.TempDir()}
		platformOwnedCleanup(t, c)
		return
	}
	dir := t.TempDir()
	stub := filepath.Join(dir, "terraform")
	body := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$PLATFORM_OWNED_CALLS\"\nexit 23\n"
	if err := os.WriteFile(stub, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	calls := filepath.Join(dir, "calls")
	cmd := exec.Command(os.Args[0], "-test.run=^TestPlatformOwnedCleanupFailure$", "-test.v")
	cmd.Env = append(quietEnviron(), "PLATFORM_OWNED_CLEANUP_CHILD=1", "PLATFORM_OWNED_STUB="+stub, "PLATFORM_OWNED_CALLS="+calls)
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("cleanup destroy failure didn't fail the test: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "cleanup destroy exited 23") {
		t.Errorf("cleanup failure doesn't report the destroy exit code:\n%s", out)
	}
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(raw)); got != "destroy -auto-approve -refresh=false -no-color" {
		t.Errorf("cleanup command = %q", got)
	}
}

// A configuration that names a network the platform made for a cluster,
// without importing it, warns at plan. The apply fails with the import to run and
// sends nothing. `terraform destroy` still works, with and without a refresh.
func TestAccPlatformOwned_NetworkNotInStateIsRefused(t *testing.T) {
	fakeOnly(t, "the platform names its own VPC")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const cluster = "acc-owned-unheld"
	id := "vpc-" + cluster + "-net"
	c := newCLIRun(t)
	network := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/" + id
	neverSent := c.sendsNothingTo(network)
	t.Cleanup(func() { platformOwnedCleanup(t, c) })
	named := clusterConfig(cluster, 1) + fmt.Sprintf(`
resource %q "adopted" {
  id   = %q
  evpn = { service_type = "l2vpn", vlan_id = "4002" }
}
`, networkType, id)
	owned := fmt.Sprintf("The network %q is owned by the platform", id)
	advice := "terraform import '<address>' " + accRegion + "/" + accProject + "/" + id
	for _, refresh := range []string{"-refresh=true", "-refresh=false"} {
		c.write(clusterConfig(cluster, 1))
		c.must("apply", "-auto-approve")
		writes := countWrites(t, network)
		sentNothing := c.sendsNothingTo(network)
		c.write(named)
		c.step("plan over the platform's network", 0, "Warning: "+owned, "plan", refresh)
		out, code := c.runCode("apply", "-auto-approve", refresh)
		if code != 1 {
			t.Errorf("the apply %s exited %d, want 1:\n%s", refresh, code, out)
		}
		mustSay(t, "the apply "+refresh, out, "Error: "+owned, advice)
		if n := countWrites(t, network); n != writes {
			t.Errorf("the apply %s sent %d writes to the network, want none", refresh, n-writes)
		}
		sentNothing("the plan and the apply " + refresh)
		c.step("destroy "+refresh, 0, "Destroy complete! Resources: 1 destroyed.", "destroy", "-auto-approve", refresh)
		requireNoManagedState(t, c)
	}
	neverSent("the whole sequence, with both clusters and their destroys,")
}

func platformOwnedCleanup(t *testing.T, c *cliRun) {
	t.Helper()
	out, code := c.runCode("destroy", "-auto-approve", "-refresh=false")
	if code != 0 {
		t.Fatalf("cleanup destroy exited %d, want 0:\n%s", code, out)
	}
}
