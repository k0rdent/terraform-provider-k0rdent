package realapi

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func testTerraformCLI(t *testing.T, path string) execpath.TerraformCLI {
	t.Helper()
	cli, err := execpath.PinTerraformCLI(path)
	if err != nil {
		t.Fatal(err)
	}
	return cli
}

func TestTerraformCommandArguments(t *testing.T) {
	t.Parallel()
	const address = "k0rdent_kubernetes_cluster.live"
	tests := []struct {
		name    string
		action  tfAction
		noColor bool
		want    string
	}{
		{"live import", tfAction{operation: tfImport, addresses: []string{address}, id: "r/p/c", vars: tfVariables{clusterName: "live", workers: "2"}}, true, "import -no-color -input=false -var cluster_name=live -var worker_nodes=2 " + address + " r/p/c"},
		{"storage init", tfAction{operation: tfInit}, true, "init -backend=false -lockfile=readonly -input=false -no-color"},
		{"storage validate", tfAction{operation: tfValidate}, true, "validate -no-color"},
		{"storage plan", tfAction{operation: tfPlan, detailed: true, vars: tfVariables{clusterName: "live"}}, true, "plan -no-color -input=false -detailed-exitcode -var cluster_name=live"},
		{"storage apply", tfAction{operation: tfApply}, true, "apply -no-color -input=false -auto-approve"},
		{"storage targeted cleanup", tfAction{operation: tfDestroy, addresses: []string{address}}, true, "destroy -no-color -input=false -auto-approve -target=" + address},
		{"storage output", tfAction{operation: tfOutput, name: "claim", format: tfJSON}, true, "output -no-color -json claim"},
		{"live raw output", tfAction{operation: tfOutput, name: "worker_nodes", format: tfRaw}, true, "output -no-color -raw worker_nodes"},
		{"supervised refresh", tfAction{operation: tfPlan, refresh: true, file: "refresh.tfplan"}, true, "plan -no-color -input=false -refresh-only -out=refresh.tfplan"},
		{"read state list", tfAction{operation: tfStateLS}, false, "state list"},
		{"storage state removal", tfAction{operation: tfStateRM, addresses: []string{address}}, true, "state rm -no-color " + address},
		{"read plan file", tfAction{operation: tfShow, file: "refresh.tfplan"}, false, "show -json refresh.tfplan"},
		{"reject operation", tfAction{operation: "providers"}, false, ""},
		{"reject import operand", tfAction{operation: tfImport, id: "-help", addresses: []string{address}}, true, ""},
		{"reject output flag", tfAction{operation: tfOutput, name: "-json"}, true, ""},
		{"reject plan path", tfAction{operation: tfShow, file: "../refresh.tfplan"}, false, ""},
		{"reject state flag", tfAction{operation: tfStateRM, addresses: []string{"-help"}}, false, ""},
		{"reject target flag", tfAction{operation: tfDestroy, addresses: []string{"-help"}}, true, ""},
		{"reject invalid worker count", tfAction{operation: tfApply, vars: tfVariables{workers: "many"}}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.action.args(tt.noColor)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("accepted invalid input, argv %q", got)
				}
			} else if err != nil || strings.Join(got, " ") != tt.want {
				t.Fatalf("got %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}
