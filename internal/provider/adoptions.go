package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func isAdoptOnly(ctx context.Context, config tfsdk.Config) bool {
	if config.Schema == nil || config.Raw.IsNull() {
		return false
	}
	var value types.Bool
	return !config.GetAttribute(ctx, path.Root(adoptOnlyAttribute), &value).HasError() && value.ValueBool()
}
