package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

func clusterCreateKey(ctx context.Context, config tfsdk.Config, plan clusterModel, diags *diag.Diagnostics) createKey {
	key, ok := checkedCreateKey(plan.ID, true, nameCluster, diags)
	if !ok {
		return key
	}
	configuredToken := configuredCreateToken(ctx, config, diags)
	key.adoptUID = configuredAdoptUID(ctx, config, diags).ValueString()
	if diags.HasError() {
		return key
	}
	if !configuredToken.IsNull() {
		key.token = configuredToken.ValueString()
		key.durableToken = true
	}
	return key
}
