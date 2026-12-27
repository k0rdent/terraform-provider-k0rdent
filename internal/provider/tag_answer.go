package provider

import (
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type tagAnswer struct {
	present   bool
	onlyToken bool

	tags map[string]string

	unreadable map[string]any
}

func isOwnershipTag(key string) bool {
	return key == createTokenTag() || key == derivedOwnershipTag
}

func tagAnswerOf[V any](tags *map[string]V) tagAnswer {
	if tags == nil {
		return tagAnswer{}
	}
	a := tagAnswer{present: true, tags: make(map[string]string, len(*tags))}
	providerTags := 0
	for k, v := range *tags {
		if isOwnershipTag(k) {
			providerTags++
			continue
		}
		if s, ok := any(v).(string); ok {
			a.tags[k] = s
			continue
		}
		if a.unreadable == nil {
			a.unreadable = map[string]any{}
		}
		a.unreadable[k] = v
	}
	a.onlyToken = providerTags > 0 && providerTags == len(*tags)
	return a
}

func tagAnswerOfRequired[V any](tags map[string]V) tagAnswer {
	return tagAnswerOf(presentMap(tags))
}

func (a tagAnswer) forResource(prior types.Map) (types.Map, diag.Diagnostics) {
	var diags diag.Diagnostics
	if !a.present {
		return types.MapNull(types.StringType), diags
	}
	for _, k := range sortedKeys(a.unreadable) {
		diags.AddWarning(
			"A tag on this resource is not a string",
			fmt.Sprintf("Tag %q holds a %T, which a Terraform map of strings cannot represent. "+
				"It was set through something other than this provider and is left alone.", k, a.unreadable[k]),
		)
	}
	if len(a.tags) == 0 && len(a.unreadable) > 0 && !prior.IsNull() {
		return prior, diags
	}
	return types.MapValueMust(types.StringType, mapElements(a.tags)), diags
}

func (a tagAnswer) forDataSource() types.Map {
	if !a.present || a.onlyToken {
		return types.MapNull(types.StringType)
	}
	return types.MapValueMust(types.StringType, mapElements(a.tags))
}

func (a tagAnswer) forList() types.Map {
	if len(a.tags) == 0 {
		return types.MapNull(types.StringType)
	}
	return types.MapValueMust(types.StringType, mapElements(a.tags))
}
