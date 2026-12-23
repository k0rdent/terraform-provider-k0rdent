package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestOptionalScalarPointersPreservePresence(t *testing.T) {
	for _, value := range []types.String{types.StringNull(), types.StringUnknown()} {
		if got := optionalString(value); got != nil {
			t.Errorf("optionalString(%v) = %q, want nil", value, *got)
		}
	}
	if got := optionalString(types.StringValue("")); got == nil || *got != "" {
		t.Errorf("an explicit empty string must produce a pointer to the empty string, got %v", got)
	}

	for _, value := range []types.Bool{types.BoolNull(), types.BoolUnknown()} {
		if got := optionalBool(value); got != nil {
			t.Errorf("optionalBool(%v) = %t, want nil", value, *got)
		}
	}
	if got := optionalBool(types.BoolValue(false)); got == nil || *got {
		t.Errorf("an explicit false must produce a pointer to false, got %v", got)
	}
}
