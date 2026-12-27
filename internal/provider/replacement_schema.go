package provider

import (
	"context"
	"reflect"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
)

// IsReplacementModifier reports whether a modifier documents a replacement rule.
// The framework's RequiresReplace family shares one unexported type per attribute kind. The
// name is the framework's, so TestReplacementModifiersAreRecognised pins it: an
// upgrade that renames the type fails that test rather than quietly unguarding
// every resource.
func IsReplacementModifier(m any) bool {
	if modifier, ok := m.(interface{ documentsReplacement() bool }); ok {
		return modifier.documentsReplacement()
	}
	t := reflect.TypeOf(m)
	if t == nil {
		return false
	}
	return t.Name() == "requiresReplaceIfModifier" &&
		strings.HasPrefix(t.PkgPath(), "github.com/hashicorp/terraform-plugin-framework/resource/schema/")
}

const allowReplaceAttribute = "allow_replace"

type tenantState struct {
	noun        string
	loses       string
	letsThrough func(ctx context.Context, p path.Path, private privateState) bool
}
