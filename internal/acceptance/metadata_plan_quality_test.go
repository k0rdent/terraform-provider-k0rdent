package acceptance

import (
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

// These walkthrough changes edit a label or the port of a single rule.
// The applied resources, data sources and outputs can stay known in the plan.
func requireKnownMetadataPlan(t *testing.T, scenario string, plan *tfjson.Plan) {
	t.Helper()
	if leaves := metadataUnknowns(plan); len(leaves) > 0 {
		t.Fatalf("%s: metadata-only plan has %d values known after apply, want zero:\n  %s",
			scenario, len(leaves), strings.Join(leaves, "\n  "))
	}
}

func metadataUnknowns(plan *tfjson.Plan) []string {
	var leaves []string
	for _, group := range unknowns(plan) {
		for _, leaf := range group {
			leaves = append(leaves, leaf.addr+"."+leaf.path)
		}
	}
	for name, change := range plan.OutputChanges {
		walkUnknown(change.AfterUnknown, "", "", func(path, _ string) {
			if path == "" {
				leaves = append(leaves, "output."+name)
				return
			}
			leaves = append(leaves, "output."+name+"."+path)
		})
	}
	slices.Sort(leaves)
	return leaves
}

func TestMetadataPlanUnknownsIncludeDependentOutputs(t *testing.T) {
	t.Parallel()
	plan := parsePlan(t, `{
		"format_version": "1.2",
		"resource_changes": [
			{"address":"x_net.a","mode":"managed","type":"x_net",
			 "change":{"actions":["update"],"after_unknown":{"id":true,"label":false}}},
			{"address":"data.x_dns.a","mode":"data","type":"x_dns",
			 "change":{"actions":["read"],"after_unknown":{"name":true}}}
		],
		"output_changes": {
			"endpoint": {"actions":["update"],"after_unknown":true},
			"network": {"actions":["update"],"after_unknown":{"label":false,"id":true}}
		}
	}`)
	want := []string{"data.x_dns.a.name", "output.endpoint", "output.network.id", "x_net.a.id"}
	if got := metadataUnknowns(plan); !slices.Equal(got, want) {
		t.Fatalf("unknown values = %v, want %v", got, want)
	}
}
