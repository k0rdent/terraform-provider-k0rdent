package provider

import (
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

type Meta struct {
	Client *k0rdent.ClientWithResponses

	Endpoint string

	Region  string
	Project string

	DefaultTags defaultTags

	Wait waitConfig

	planSignIn planSignInBudget

	regionList memo[struct{}, k0rdent.RegionPage]

	projectRegions memo[string, projectRegionAnswer]

	addressPools memo[string, k0rdent.AddressPool]

	poolCatalogs memo[string, template.ClusterType]

	listedLeftovers memo[string, []leftover]

	// command names the Terraform command of this walk, or is empty.
	command string

	caches     familyCaches
	plannedIDs plannedIDs
	takeovers  *takeovers
	// failedCreates belongs to takeovers, but lasts for this walk only.
	failedCreates failedCreates
	adoptions     adoptions
	doubtful      doubtfulClusters

	plannedShrinks plannedShrinks

	freed freedLedger

	DeleteNonemptyProjects bool

	// Only the synthetic upgrade tests enable this policy.
	syntheticUpgradePoolGrowth bool
}

func (m *Meta) RequireRegion() (string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if m.Region != "" {
		return m.Region, diags
	}
	diags.AddError(
		"No region configured",
		fmt.Sprintf(
			"This resource is regional and the provider has no region.\n\n"+
				"Set the `region` attribute in the provider block or the %s environment variable. "+
				"Call `%s` for the valid region IDs for this deployment.",
			EnvVar(envRegion), regionsOperation,
		),
	)
	return "", diags
}

func (m *Meta) RequireProject() (string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if m.Project != "" {
		return m.Project, diags
	}
	diags.AddError(
		"No project configured",
		fmt.Sprintf(
			"This resource is project-scoped and the provider has no project.\n\n"+
				"Set the `project` attribute in the provider block or the %s environment variable. "+
				"The value is the project's `id`.",
			EnvVar(envProject),
		),
	)
	return "", diags
}
