package acceptance

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAccResume_KeepsStableLink(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if realAPI {
		t.Fatal("local fake required")
	}
	for _, tc := range []struct{ kind, path string }{
		{networkType, "networking/networks"}, {fileStoreType, "storage/file-stores"}, {instanceGroupType, "compute/instance-groups"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			tr := newLifecycleTrace(t, "probe")
			name := "probe-" + strings.ReplaceAll(tc.kind, "_", "-")
			link := "/v1/regions/" + accRegion + "/projects/" + accProject + "/" + tc.path + "/" + name
			config := func(budget, expr string) {
				var hcl string
				switch tc.kind {
				case networkType:
					hcl = addLifecycleTimeout(evpnConfig(name, createsSlowly), budget)
				case fileStoreType:
					hcl = addLifecycleTimeout(fileStoreConfig(name, createsSlowly, 1024, "{}"), budget)
				case instanceGroupType:
					hcl = slowObject(tc.kind, name, createsSlowly, "create = "+budget)
				}
				id := fmt.Sprintf("%q", name)
				if strings.HasSuffix(expr, ".self_link") {
					id = tc.kind + ".test.id"
				}
				hcl += fmt.Sprintf(`
resource "terraform_data" "by_id" { triggers_replace = %s }
`, id)
				tr.c.write(hcl + fmt.Sprintf("\nresource \"terraform_data\" \"consumer\" { triggers_replace = %s }\n", expr))
			}
			literal := fmt.Sprintf("%q", link)
			config(`"1s"`, literal)
			tr.c.must("apply", "-auto-approve", "-target=terraform_data.consumer", "-target=terraform_data.by_id")
			tr.expect(1, "apply", "-auto-approve")
			tr.c.must("untaint", tc.kind+".test")
			for _, expr := range []string{literal, tc.kind + ".test.self_link"} {
				config(`"2m"`, expr)
				tr.c.must("plan", "-out=probe.tfplan")
				raw := tr.c.must("show", "-json", "probe.tfplan")
				var plan struct {
					Changes []struct {
						Address string
						Change  struct {
							Actions       []string
							Before, After map[string]any
							Unknown       map[string]any `json:"after_unknown"`
						}
					} `json:"resource_changes"`
				}
				if err := json.Unmarshal([]byte(raw), &plan); err != nil {
					t.Fatal(err)
				}
				count := 0
				for _, v := range plan.Changes {
					t.Logf("expression=%s address=%s actions=%v", expr, v.Address, v.Change.Actions)
					switch v.Address {
					case "terraform_data.by_id":
						count++
						if v.Change.Before["triggers_replace"] != name || strings.Join(v.Change.Actions, ",") != "no-op" {
							t.Fatal("ID consumer changed")
						}
					case "terraform_data.consumer":
						count++
						if v.Change.Before["triggers_replace"] != link || v.Change.After["triggers_replace"] != link || strings.Join(v.Change.Actions, ",") != "no-op" {
							t.Errorf("consumer of %s must keep its existing link without replacement", expr)
						}
					case tc.kind + ".test":
						count++
						if v.Change.Unknown["self_link"] == true || v.Change.After["self_link"] != link || v.Change.Unknown["id"] == true {
							t.Errorf("plan lost the stable link or ID: %v", v.Change.Unknown)
						}
						if v.Change.Before["self_link"] != link {
							t.Fatalf("unexpected refreshed link %v", v.Change.Before["self_link"])
						}
					}
				}
				if count != 3 {
					t.Fatalf("expected three resources in the plan, found %d", count)
				}
			}
			if t.Failed() {
				return
			}
			tr.c.must("apply", "probe.tfplan")
			var state struct {
				Values struct {
					Root struct {
						Resources []struct {
							Address string
							Values  map[string]any
						}
					} `json:"root_module"`
				}
			}
			if err := json.Unmarshal([]byte(tr.c.must("show", "-json")), &state); err != nil {
				t.Fatal(err)
			}
			wanted := map[string]string{tc.kind + ".test": "self_link", "terraform_data.consumer": "triggers_replace"}
			for _, resource := range state.Values.Root.Resources {
				attr, ok := wanted[resource.Address]
				if !ok {
					continue
				}
				if resource.Values[attr] != link {
					t.Fatalf("%s.%s changed to %v", resource.Address, attr, resource.Values[attr])
				}
				delete(wanted, resource.Address)
			}
			if len(wanted) != 0 {
				t.Fatalf("missing state for %v", wanted)
			}
			tr.c.must("plan", "-detailed-exitcode")
			tr.c.must("destroy", "-auto-approve")
		})
	}
}
