package provider

import (
	"reflect"
	"strings"
)

// IsReplacementModifier reports whether a plan modifier is one of the framework's
// RequiresReplace family, which share one unexported type per attribute kind. The
// name is the framework's, so TestReplacementModifiersAreRecognised pins it: an
// upgrade that renames the type fails that test rather than quietly unguarding
// every resource.
func IsReplacementModifier(m any) bool {
	t := reflect.TypeOf(m)
	if t == nil {
		return false
	}
	return t.Name() == "requiresReplaceIfModifier" &&
		strings.HasPrefix(t.PkgPath(), "github.com/hashicorp/terraform-plugin-framework/resource/schema/")
}

const allowReplaceAttribute = "allow_replace"
