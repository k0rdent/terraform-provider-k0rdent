package provider

import (
	"fmt"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func resumeValuesMatch(planned, prior tftypes.Value) bool {
	if !planned.IsKnown() {
		return true
	}
	if !prior.IsKnown() || planned.IsNull() || prior.IsNull() {
		return planned.Equal(prior)
	}
	switch planned.Type().(type) {
	case tftypes.Object, tftypes.Map:
		return resumeMapsMatch(planned, prior)
	case tftypes.Tuple:
		return resumeTuplesMatch(planned, prior)
	default:
		return planned.IsFullyKnown() && planned.Equal(prior)
	}
}

func resumeMapsMatch(planned, prior tftypes.Value) bool {
	var want, have map[string]tftypes.Value
	if planned.As(&want) != nil || prior.As(&have) != nil || len(want) != len(have) {
		return false
	}
	for name, value := range want {
		other, ok := have[name]
		if !ok || !resumeValuesMatch(value, other) {
			return false
		}
	}
	return true
}

func resumeTuplesMatch(planned, prior tftypes.Value) bool {
	var want, have []tftypes.Value
	if planned.As(&want) != nil || prior.As(&have) != nil || len(want) != len(have) {
		return false
	}
	for i := range want {
		if !resumeValuesMatch(want[i], have[i]) {
			return false
		}
	}
	return true
}

func fillUnknown(plan, fresh tftypes.Value) (tftypes.Value, error) {
	return tftypes.Transform(plan, func(at *tftypes.AttributePath, planned tftypes.Value) (tftypes.Value, error) {
		if planned.IsKnown() {
			return planned, nil
		}
		value, _, err := tftypes.WalkAttributePath(fresh, at)
		if err != nil {
			return planned, err
		}
		read, ok := value.(tftypes.Value)
		if !ok {
			return planned, fmt.Errorf("%s isn't a value in the confirmed read", at)
		}
		if !read.IsFullyKnown() {
			return planned, fmt.Errorf("the read did not supply a known value at %s", at)
		}
		return read, nil
	})
}
