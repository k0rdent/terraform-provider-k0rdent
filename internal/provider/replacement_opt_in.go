package provider

import "github.com/hashicorp/terraform-plugin-go/tftypes"

func sameButOptIn(a, b tftypes.Value) bool {
	if a.IsNull() || b.IsNull() || !a.IsKnown() || !b.IsKnown() {
		return a.Equal(b)
	}
	var x, y map[string]tftypes.Value
	if a.As(&x) != nil || b.As(&y) != nil || len(x) != len(y) {
		return a.Equal(b)
	}
	for name, v := range x {
		if name != allowReplaceAttribute && !v.Equal(y[name]) {
			return false
		}
	}
	return true
}
