package main

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	terraformImport = "import"
	terraformOutput = "output"
)

type demoTerraformVars struct{ endpoint, workers string }

type demoTerraformAction struct {
	operation       string
	vars            demoTerraformVars
	cluster, output string
}

var demoClusterName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (a demoTerraformAction) args() ([]string, error) {
	address := provider.ProviderTypeName + "_kubernetes_cluster.demo"
	var args []string
	switch a.operation {
	case "apply", "destroy":
		args = []string{a.operation, flagAutoApprove, flagNoInput, flagNoColor}
	case "plan":
		args = []string{"plan", flagDetailedExitcode, flagNoInput, flagNoColor}
	case terraformImport:
		if !demoClusterName.MatchString(a.cluster) {
			return nil, fmt.Errorf("invalid demo cluster name %q", a.cluster)
		}
		args = []string{terraformImport, flagNoInput, flagNoColor}
	case "state rm":
		return []string{"state", "rm", flagNoColor, address}, nil
	case terraformOutput:
		if a.output != "cluster" && a.output != "cluster_type_round_trip" {
			return nil, fmt.Errorf("unknown demo output %q", a.output)
		}
		return []string{terraformOutput, flagNoColor, a.output}, nil
	default:
		return nil, fmt.Errorf("unknown demo Terraform operation %q", a.operation)
	}
	if !validDemoEndpoint(a.vars.endpoint) {
		return nil, fmt.Errorf("invalid demo endpoint %q", a.vars.endpoint)
	}
	args = append(args, "-var", "endpoint="+a.vars.endpoint)
	if a.vars.workers != "" {
		if workers, err := strconv.Atoi(a.vars.workers); err != nil || workers < 0 {
			return nil, fmt.Errorf("invalid demo worker count %q", a.vars.workers)
		}
		args = append(args, "-var", "worker_nodes="+a.vars.workers)
	}
	if a.operation == terraformImport {
		args = append(args, address, a.cluster)
	}
	return args, nil
}

func validDemoEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	if !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" {
		return false
	}
	hasQuery := u.RawQuery != "" || u.ForceQuery
	hasOriginSuffix := u.Path != "" || hasQuery || u.Fragment != ""
	return u.User == nil && !hasOriginSuffix
}
