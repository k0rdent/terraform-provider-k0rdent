package main

import (
	"strings"
	"testing"
)

func TestDemoTerraformArguments(t *testing.T) {
	t.Parallel()
	vars := demoTerraformVars{endpoint: "http://127.0.0.1:4321", workers: "0"}
	for _, tt := range []struct {
		action demoTerraformAction
		want   string
	}{
		{demoTerraformAction{operation: "apply", vars: vars}, "apply -auto-approve -input=false -no-color -var endpoint=http://127.0.0.1:4321 -var worker_nodes=0"},
		{demoTerraformAction{operation: "import", vars: vars, cluster: "demo"}, "import -input=false -no-color -var endpoint=http://127.0.0.1:4321 -var worker_nodes=0 k0rdent_kubernetes_cluster.demo demo"},
		{demoTerraformAction{operation: "state rm"}, "state rm -no-color k0rdent_kubernetes_cluster.demo"},
		{demoTerraformAction{operation: "output", output: "cluster"}, "output -no-color cluster"},
		{demoTerraformAction{operation: "import", vars: vars, cluster: "-help"}, ""},
		{demoTerraformAction{operation: "output", output: "-raw"}, ""},
	} {
		args, err := tt.action.args()
		if tt.want == "" {
			if err == nil {
				t.Errorf("accepted invalid demo operation with argv %q", args)
			}
		} else if err != nil || strings.Join(args, " ") != tt.want {
			t.Errorf("got %q, %v, want %q", args, err, tt.want)
		}
	}
}

func TestDemoTerraformEndpoint(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, endpoint string
	}{
		{"off-host", "http://192.0.2.1:4321"},
		{"wrong-scheme", "https://127.0.0.1:4321"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			action := demoTerraformAction{operation: "apply", vars: demoTerraformVars{endpoint: tt.endpoint, workers: "0"}}
			args, err := action.args()
			if err == nil || !strings.Contains(err.Error(), "invalid demo endpoint") {
				t.Fatalf("args accepted endpoint %q: %q, %v", tt.endpoint, args, err)
			}
		})
	}
}
