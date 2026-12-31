package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// PlanResourceChange warns if the plan went on without a lookup for want of an
// access token.
func (s *registeringServer) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	var aliasRow aliasPlanRow
	if s.shareAliasPlans {
		ctx = context.WithValue(ctx, aliasPlanKey{}, &aliasRow)
	}
	ctx, missed := s.watchPlanSignIn(s.creates.planning(ctx, req.TypeName))
	var looks *search
	if isNull(req.PriorState) && !isNull(req.ProposedNewState) {
		looks = s.creates.watch(ctx, s.server, req.TypeName, req.Config)
	}
	resp, err := s.redactingProtocolServer.PlanResourceChange(ctx, req)
	if resp != nil {
		if err == nil {
			err = planAliasMoveResolution(ctx, req, resp, func() tftypes.Type {
				return s.creates.resourceType(ctx, s.server, req.TypeName)
			})
		}
		aliasRow.warnReplacement(ctx, resp)
		resp.Diagnostics = warnUnchecked(resp.Diagnostics, missed())
		if s.shareAliasPlans && !hasProtocolError(resp.Diagnostics) {
			s.creates.configured().stampAliasResolution(ctx, req.TypeName, resp.PlannedPrivate)
			s.creates.configured().recordWebhookTakeoverPlan(ctx, req, resp)
		}
		if err == nil && s.shareAliasPlans && isNull(req.PriorState) && !isNull(resp.PlannedState) && !hasProtocolError(resp.Diagnostics) {
			err = stampAliasCreator(resp)
		}
	}
	looks.finishPlan(err != nil || resp == nil || hasProtocolError(resp.Diagnostics))
	return resp, err
}

func (s *registeringServer) PlanAction(ctx context.Context, req *tfprotov6.PlanActionRequest) (*tfprotov6.PlanActionResponse, error) {
	ctx, missed := s.watchPlanSignIn(ctx)
	resp, err := s.redactingProtocolServer.PlanAction(ctx, req)
	if resp != nil {
		resp.Diagnostics = warnUnchecked(resp.Diagnostics, missed())
	}
	return resp, err
}

func (s *registeringServer) watchPlanSignIn(ctx context.Context) (context.Context, func() bool) {
	if s.standalonePlan {
		if meta := s.creates.configured(); meta != nil {
			ctx = context.WithValue(ctx, planSignInKey{}, &meta.planSignIn)
		}
	}
	return k0rdent.WithTokenMiss(ctx)
}

// warnUnchecked leaves a plan that failed alone, because its error says why.
func warnUnchecked(diags []*tfprotov6.Diagnostic, missed bool) []*tfprotov6.Diagnostic {
	if !missed || hasProtocolError(diags) {
		return diags
	}
	return append(diags, &tfprotov6.Diagnostic{
		Severity: tfprotov6.DiagnosticSeverityWarning,
		Summary:  "Planned without checking the platform",
		Detail: "The provider couldn't get an access token, so it planned this without one or more of its lookups on the platform. " +
			"The apply can fail, or overwrite settings that this plan doesn't show, such as the security groups that a VPC already has. " +
			"Check the configured endpoint, the credentials, and this machine's network, then plan again.",
	})
}
