package securitygroup

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// ListSecurityGroupsEffective reads the effective groups for one object, such
// as a VPC or an instance. It returns the HTTP answer for diagnostics and an
// error when the report is missing its object identity, VPC list or rule
// arrays, or describes a different object.
func (c Client) ListSecurityGroupsEffective(ctx context.Context, region, project string, params *k0rdent.ListSecurityGroupsEffectiveParams, edits ...k0rdent.RequestEditorFn) (Effective, behavior.Response, error) {
	const operation = "listSecurityGroupsEffective"
	answer, err := behavior.Exchange(ctx, c.policy, http.MethodGet, operation,
		func(ctx context.Context) (*http.Response, error) {
			return c.wire.ListSecurityGroupsEffective(ctx, region, project, params, edits...)
		})
	if err != nil {
		return Effective{}, answer, err
	}
	report, err := behavior.Decode[Effective](answer, operation, http.StatusOK)
	if err != nil {
		return Effective{}, answer, err
	}
	if err := report.check(params); err != nil {
		failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
		failure.Message = err.Error()
		return Effective{}, answer, failure
	}
	return report, answer, nil
}

func (e Effective) check(scope *k0rdent.ListSecurityGroupsEffectiveParams) error {
	if e.Object.Id == "" || e.Object.Kind == "" {
		return errors.New("response is missing the effective security group object identity")
	}
	if scope != nil && (e.Object.Id != scope.ObjectId || string(e.Object.Kind) != string(scope.ObjectKind)) {
		return errors.New("effective security group report is for a different object")
	}
	if e.Vpcs == nil {
		return errors.New("response is missing required array vpcs")
	}
	if e.Object.Kind == k0rdent.EffectiveSecurityGroupsObjectKindVpc && (len(e.Vpcs) != 1 || e.Vpcs[0].Id != e.Object.Id) {
		return errors.New("effective security group report does not describe the requested VPC")
	}
	for _, block := range e.Vpcs {
		if err := block.check(); err != nil {
			return err
		}
	}
	return nil
}

func (v EffectiveVPC) check() error {
	switch {
	case v.Id == "":
		return errors.New("effective security group report contains a VPC without an ID")
	case v.SecurityGroups == nil:
		return fmt.Errorf("VPC %q is missing required array securityGroups", v.Id)
	case v.SecurityGroupRules.Ingress == nil:
		return fmt.Errorf("VPC %q is missing required array securityGroupRules.ingress", v.Id)
	case v.SecurityGroupRules.Egress == nil:
		return fmt.Errorf("VPC %q is missing required array securityGroupRules.egress", v.Id)
	default:
		return nil
	}
}
