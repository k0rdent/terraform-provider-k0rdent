package securitygroup

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

// FromWire converts a generated security group into the shared Group. The rule
// count is copied so later changes to the wire value leave it untouched.
func FromWire(value k0rdent.SecurityGroup) Group {
	out := Group{groupFields: groupFields(value), Rules: Rules(value.Rules)}
	if value.RuleCount != nil {
		out.RuleCount = new(int64(*value.RuleCount))
	}
	return out
}
