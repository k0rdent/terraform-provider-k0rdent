package provider

import (
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// uncheckedReplacement names what the new object needs and nothing can check
// before the old one is deleted. Terraform sends that delete before it creates
// or evaluates anything the replacement depends on, and the delete request has
// no configuration.
func uncheckedReplacement(kind, own string, open []string, sameName bool) (summary, detail string) {
	keep := "To keep %[2]q until then, set `create_before_destroy = true` in the `lifecycle` block"
	if sameName {
		keep += ", and give the new one an `id` that no other %[1]s has"
	}
	return fmt.Sprintf("The %s can be deleted before its replacement is checked", kind),
		fmt.Sprintf("Unless `create_before_destroy` is set, apply deletes %[2]q before it can check this:\n\n%[3]s\n\n"+
			"If the new %[1]s can't be created, %[2]q is already gone. "+keep+".", kind, own, strings.Join(open, "\n"))
}

// changedReplacementToken covers a new ID that comes from a token other than
// the one that named the old object. Such a token can be a new one in every
// run, and the plan can't see whether it's ephemeral.
func changedReplacementToken(kind, own string) (summary, detail string) {
	return fmt.Sprintf("The %s is deleted before its new `create_token` can be checked", kind),
		fmt.Sprintf("This plan replaces the %[1]s %[2]q. The new `id` comes from `create_token`, and %[2]q wasn't named by this token. "+
			"Unless `create_before_destroy` is set, apply deletes %[2]q first.\n\n"+
			"If the token changes again before the apply, for example because it comes from an ephemeral resource that makes a new one in each run, "+
			"the apply then stops with `Provider produced inconsistent final plan`, and %[2]q is already gone.\n\n"+
			"Give the plan and the apply the same token, or set an `id` that no other %[1]s has. "+
			"`create_before_destroy` alone doesn't help. %[2]q then outlives the failed apply, but the next apply deletes it.", kind, own)
}

// partlyUnknown reports an unknown value, or a collection with an unknown element.
func partlyUnknown(value attr.Value) bool {
	switch value := value.(type) {
	case types.List:
		for _, elem := range value.Elements() {
			if elem.IsUnknown() {
				return true
			}
		}
	case types.Map:
		for _, elem := range value.Elements() {
			if elem.IsUnknown() {
				return true
			}
		}
	}
	return value != nil && value.IsUnknown()
}
