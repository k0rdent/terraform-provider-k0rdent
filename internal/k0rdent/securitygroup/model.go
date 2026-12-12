// Package securitygroup contains the shared security group models.
package securitygroup

import (
	"encoding/json"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type groupFields k0rdent.SecurityGroup

// Group is a security group together with its rules and rule count. Fields
// carried over from the wire type hold the identity, name and owner the API
// reported.
type Group struct {
	groupFields

	RuleCount *int64 `json:"ruleCount,omitempty"`
	Rules     Rules  `json:"rules"`
}

// IsTenantOwned reports whether the group has no platform owner.
func (g Group) IsTenantOwned() bool {
	return g.OwnerKind == nil
}

// IsVPCDefault reports whether the group is managed by the platform for a VPC.
func (g Group) IsVPCDefault() bool {
	return g.OwnerKind != nil && *g.OwnerKind == k0rdent.SecurityGroupOwnerKindVpc
}

// CheckRuleLists requires both rule arrays in a complete group observation.
func (g Group) CheckRuleLists(response *http.Response, body []byte, operation string) error {
	var missing string
	switch {
	case g.Rules.Ingress == nil:
		missing = "rules.ingress"
	case g.Rules.Egress == nil:
		missing = "rules.egress"
	default:
		return nil
	}
	failure := k0rdent.NewAPIError(response, body)
	failure.Operation = operation
	failure.Message = "response is missing required array " + missing
	return failure
}

type pageFields k0rdent.SecurityGroupPage

// Page is one page of groups as the server returned it. TotalCount is nil when
// the server left the total out.
type Page struct {
	pageFields
	SecurityGroups []Group `json:"securityGroups"`
}

type effectiveFields k0rdent.EffectiveSecurityGroups

// Effective is the effective security group report for one object. Vpcs holds
// one block for each VPC the report covers.
type Effective struct {
	effectiveFields
	Vpcs []EffectiveVPC `json:"vpcs"`
}

type effectiveVPCFields k0rdent.EffectiveSecurityGroupsVPC

// EffectiveVPC is the effective groups and merged rules for a single VPC.
type EffectiveVPC struct {
	effectiveVPCFields
	SecurityGroups []EffectiveGroup `json:"securityGroups"`
}

type effectiveGroupFields k0rdent.EffectiveSecurityGroup

// EffectiveGroup is one group in an effective report, with the number of rules
// it contributes to the merged lists.
type EffectiveGroup struct {
	effectiveGroupFields
	RuleCount int64 `json:"ruleCount"`
}

// Rules contains first-match rule lists for each traffic direction.
type Rules k0rdent.SecurityGroupRules

// MarshalJSON sends an empty array for an unset direction. The API requires
// both arrays whenever a request supplies a rule set.
func (r Rules) MarshalJSON() ([]byte, error) {
	if r.Egress == nil {
		r.Egress = []k0rdent.SecurityGroupRule{}
	}
	if r.Ingress == nil {
		r.Ingress = []k0rdent.SecurityGroupRule{}
	}
	return json.Marshal(k0rdent.SecurityGroupRules(r))
}

type createFields k0rdent.SecurityGroupCreateRequest

// CreateRequest is the body for creating a group. A nil Rules field lets the
// server apply its own empty rule set.
type CreateRequest struct {
	createFields

	// Rules is nil to create the group with the server's empty rule set.
	Rules *Rules `json:"rules,omitempty"`
}

// Wire converts the request to the generated API type for sending.
func (r CreateRequest) Wire() k0rdent.SecurityGroupCreateRequest {
	wire := k0rdent.SecurityGroupCreateRequest(r.createFields)
	wire.Rules = (*k0rdent.SecurityGroupRules)(r.Rules)
	return wire
}

type updateFields k0rdent.SecurityGroupUpdateRequest

// UpdateRequest is the body for patching a group. A nil Rules field leaves the
// existing rules in place.
type UpdateRequest struct {
	updateFields

	// Rules replaces both lists. A nil pointer keeps the existing rules.
	Rules *Rules `json:"rules,omitempty"`
}
