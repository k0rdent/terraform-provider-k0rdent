package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

// Run the same configuration and edit on an empty environment for each
// version. Compare after_unknown so a planned null counts as known.
func TestAccPlanKnown_PreviousRelease(t *testing.T) {
	t.Parallel()
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release comparison")
		return
	}
	fakeOnly(t, "compares two creates against the fake")
	rc, err := os.ReadFile(mirrorRelease(t, "0.1.0"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range knownPlanFixtures() {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			old := knownPlans(t, string(rc), "0.1.0", test)
			current := knownPlans(t, string(rc), candidateVersion, test)
			for i, phase := range []string{"create", "update", "empty plan"} {
				lost := newlyUnknown(old[i].After, old[i].AfterUnknown, current[i].AfterUnknown, "")
				var want []string
				var reason string
				if i == 0 {
					switch test.name {
					case "evpn":
						want = []string{"evpn.dhcp_enabled"}
						reason = "the platform can report true when DHCP is omitted"
					case "infiniband":
						want = []string{"infiniband.index0", "infiniband.ip_over_ib"}
						reason = "the fabric can set either omitted flag to true"
					case "subnet":
						want = []string{"description", "display_name"}
						reason = "the platform can fill in either omitted field during create"
					}
				}
				if !slices.Equal(lost, want) {
					t.Errorf("%s %s newly unknown = %v, want %v", phase, test.address, lost, want)
				}
				if reason != "" {
					t.Logf("%s %s newly unknown %v because %s", phase, test.address, lost, reason)
				}
			}
		})
	}
}

type knownPlanFixture struct {
	name, address, create, update string
}

func knownPlanFixtures() []knownPlanFixture {
	const id = "acc-plan-release-"
	subnet := strings.ReplaceAll(subnetConfig(id+"parent", id+"subnet"), "  allocate_gateway = true\n", "")
	remote := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	peer := peeringConfig(id+"peer-owner", id+"peer", remote)
	hook := webhookConfigFixedSecret(webhookURL(id+"hook"), []string{"io.k0rdent.cluster.ready.v1"}, id)
	binding := vpcBindingConfig(id+"binding-owner", id+"binding-group", false)
	times := func(cfg, next string) string {
		return strings.Replace(cfg, next, "  timeouts { create = \"30m\" }\n"+next, 1)
	}
	rename := func(name, addr, cfg string) knownPlanFixture {
		return knownPlanFixture{name, addr, cfg, renamed(cfg)}
	}
	fabric := func(name, block string) knownPlanFixture {
		cfg := fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  display_name = \"acceptance\"\n  %s\n}\n", networkType, id+name, block)
		return rename(name, networkAddr, cfg)
	}
	return []knownPlanFixture{
		rename("cluster", clusterAddr, clusterConfig(id+"cluster", 2)),
		rename("instance-group", instanceGroupAddr, everyPoolInstanceGroupConfig(id+"group", 1, "control-plane")),
		rename("evpn", networkAddr, evpnConfig(id+"evpn", "acceptance")),
		fabric("infiniband", `infiniband = { partition = "training" }`),
		fabric("nvlink", `nvlink = { partition = "training" }`),
		{"subnet", subnetAddr, subnet, times(subnet, "  exclude_ranges")},
		rename("security-group", securityGroupAddr, securityGroupConfig(id+"security", false)),
		{"peering", peeringAddr, peer, times(peer, "  depends_on")},
		{"vpc-binding", vpcBindingAddr, binding, times(binding, "  security_groups")},
		rename("file-store", fileStoreAddr, fileStoreConfig(id+"store", "acceptance", 100, oneConsumer)),
		{"project", projectAddr, projectConfig(id+"project", "acceptance", "plan comparison"),
			projectConfig(id+"project", "renamed", "plan comparison")},
		{"webhook", webhookAddr, hook, strings.TrimSuffix(hook, "}\n") + "  rotation_overlap = false\n}\n"},
	}
}

func knownPlans(t *testing.T, rc, version string, test knownPlanFixture) []*tfjson.Change {
	t.Helper()
	c := newCLIRunWithConfig(t, func() string { return rc })
	c.addEnv("TF_PLUGIN_CACHE_DIR", "")
	write := func(config string) {
		writeFile(t, filepath.Join(c.dir, "main.tf"), requirePrevious(version)+config)
	}
	write(test.create)
	c.must("init")
	defer c.must("destroy", "-auto-approve")
	out := make([]*tfjson.Change, 0, 3)
	for i, config := range []string{test.create, test.update, test.update} {
		write(config)
		file := "known.tfplan"
		args := []string{"plan", "-out=" + file}
		if i == 2 {
			args = append(args, "-detailed-exitcode")
		}
		c.must(args...)
		p := parsePlan(t, c.must("show", "-json", file))
		want := []tfjson.Action{tfjson.ActionCreate, tfjson.ActionUpdate, tfjson.ActionNoop}[i]
		out = append(out, knownPlanChange(t, p, version, test.address, want))
		if i < 2 {
			c.must("apply", file)
		}
	}
	return out
}

func knownPlanChange(t *testing.T, p *tfjson.Plan, version, address string, want tfjson.Action) *tfjson.Change {
	t.Helper()
	for _, r := range p.ResourceChanges {
		if r.Address == address {
			if !slices.Equal(r.Change.Actions, []tfjson.Action{want}) {
				t.Fatalf("%s %s actions = %v, want %v", version, address, r.Change.Actions, want)
			}
			return r.Change
		}
	}
	t.Fatalf("%s has no change for %s", version, address)
	return nil
}

// Follow the release's known shape through the candidate's unknown flags.
// If the release also marked an entire value unknown, none of its children
// could have been known. New candidate attributes have no release value.
func newlyUnknown(value, before, after any, path string) []string {
	if before == true || after == nil || after == false {
		return nil
	}
	if after == true {
		return []string{path}
	}
	var lost []string
	switch flags := after.(type) {
	case map[string]any:
		old, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		for k, v := range old {
			var flag any
			if fields, ok := before.(map[string]any); ok {
				flag = fields[k]
			}
			lost = append(lost, newlyUnknown(v, flag, flags[k], strings.TrimPrefix(path+"."+k, "."))...)
		}
	case []any:
		old, ok := value.([]any)
		if !ok {
			return nil
		}
		for i := 0; i < min(len(old), len(flags)); i++ {
			var flag any
			if elements, ok := before.([]any); ok && i < len(elements) {
				flag = elements[i]
			}
			lost = append(lost, newlyUnknown(old[i], flag, flags[i], path+"["+strconv.Itoa(i)+"]")...)
		}
	}
	slices.Sort(lost)
	return lost
}
