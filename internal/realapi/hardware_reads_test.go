package realapi

import (
	"strings"
	"testing"
)

// These are errors Terraform printed, shortened.
const (
	quotaBusy = "\nError: Could not read the project quota\n\n  with data.k0rdent_project_quota.this[0],\n  on main.tf line 742, in data \"k0rdent_project_quota\" \"this\":\n 742: data {\n\nThe platform answered 503 Service\nUnavailable.\n"
	typesCut  = "╷\n│ Error: Could not list the cluster type's versions\n│\n│   with data.k0rdent_cluster_type_versions.chosen,\n│   on main.tf line 333, in data:\n│\n│ listClusterTypeVersions: Get\n│ \"http://127.0.0.1/versions\":\n│ EOF\n╵\n"
	vpcUnread = "\nError: Could not read the VPC\n\n  with data.k0rdent_vpc.owned[\"hosts\"],\n  on main.tf line 467, in data:\n\nThe platform answered 404 Not Found.\n"
	vpcLags   = "\nError: Module output value precondition failed\n\n  on outputs.tf line 30, in output \"cluster\":\n  30:     condition = x\n\nA VPC this made isn't in project demo's list of VPCs.\n"
	badQuota  = "\nError: Could not read the project quota\n\n  with data.k0rdent_project_quota.this[0],\n  on main.tf line 742, in data:\n\nThe platform answered 403 Forbidden.\n"
	busyWrite = "\nError: Could not create the network\n\n  with k0rdent_network.this[0],\n  on main.tf line 9, in resource:\n\nThe platform answered 503 Service Unavailable.\n"
	busyState = "\nError: Could not read the cluster\n\n  with k0rdent_kubernetes_cluster.this[0],\n  on main.tf line 9, in resource:\n\nThe platform answered 502 Bad Gateway.\n"
	noSubnet  = "\nError: Resource postcondition failed\n\n  on main.tf line 9, in data \"k0rdent_subnets\" \"this\":\n\nA subnet this made isn't listed.\n"
)

func TestOnlyReadsThatCanPassAreRepeated(t *testing.T) {
	for _, tc := range []struct {
		name, log        string
		planned, changed int // transient errors during plan and apply, respectively
	}{
		{"none", "Apply complete!", 0, 0},
		{"busy quota", quotaBusy, 1, 1},
		{"cut connection", typesCut, 1, 1},
		{"VPC not readable yet", vpcUnread, 1, 1},
		{"VPC not listed yet", vpcLags, 1, 1},
		{"several", quotaBusy + typesCut + vpcLags, 3, 3},
		{"refused quota", badQuota, 0, 0},
		{"refused quota beside a busy one", quotaBusy + badQuota, 0, 0},
		{"write", busyWrite, 0, 0},
		{"managed read", busyState, 1, 0},
		{"another check", noSubnet, 0, 0},
	} {
		if got := passingErrors(tc.log, false); len(got) != tc.planned {
			t.Errorf("%s: %q in a plan, want %d", tc.name, got, tc.planned)
		}
		if got := passingErrors(tc.log, true); len(got) != tc.changed {
			t.Errorf("%s: %q in an apply, want %d", tc.name, got, tc.changed)
		}
	}
	if got := strings.Join(passingErrors(quotaBusy, true), ""); got != "data.k0rdent_project_quota.this[0]: Could not read the project quota. The platform answered 503" {
		t.Errorf("said %q", got)
	}
}
