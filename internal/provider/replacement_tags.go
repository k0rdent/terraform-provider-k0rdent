package provider

import (
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// replacementTagKeys records a known tag map when the create keeps extra
// tags. An empty slice is a known empty map. Nil permits the create to learn
// the keys after planning.
func replacementTagKeys(ctx context.Context, kind string, config tfsdk.Config, plan tfsdk.Plan) *[]string {
	if kind != networkResourceSuffix && kind != securityGroupResourceSuffix {
		return nil
	}
	var tags, planned types.Map
	if config.GetAttribute(ctx, path.Root("tags"), &tags).HasError() || !tags.IsNull() ||
		plan.GetAttribute(ctx, path.Root(tagsAllAttribute), &planned).HasError() || !fullyKnown(planned) {
		return nil
	}
	keys := sortedKeys(planned.Elements())
	return &keys
}

func extraReplacementTags(keys *[]string, live createLookup) bool {
	if keys == nil {
		return false
	}
	for key := range liveTakeoverTags(live.object) {
		if _, included := slices.BinarySearch(*keys, key); !included {
			return true
		}
	}
	return false
}
