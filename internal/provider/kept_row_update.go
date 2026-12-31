package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// planRow plans a row. An unchanged row that has to show itself becomes an
// update, with a computed attribute that's known after the apply. The apply
// plans the row again, finds no change and sends nothing.
func (l *legacyRows) planRow(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	shows := false
	resp, err := l.plan(context.WithValue(ctx, showsItselfKey{}, &shows), server, req)
	if err == nil && shows {
		err = l.planUpdate(ctx, server, req, resp)
	}
	return resp, err
}

func (l *legacyRows) planUpdate(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.PlanResourceChangeRequest, resp *tfprotov6.PlanResourceChangeResponse) error {
	if hasProtocolError(resp.Diagnostics) || len(resp.RequiresReplace) > 0 || isNull(resp.PlannedState) {
		return nil
	}
	t, err := l.typeOf(ctx, server, req.TypeName)
	if err != nil {
		return err
	}
	prior, err := req.PriorState.Unmarshal(t)
	if err != nil {
		return err
	}
	planned, err := resp.PlannedState.Unmarshal(t)
	if err != nil || !planned.Equal(prior) {
		return err
	}
	var values map[string]tftypes.Value
	if err := planned.As(&values); err != nil {
		return err
	}
	for _, name := range []string{nameState, nameCreatedAt, nameStatus} {
		if at, has := values[name]; has {
			values[name] = tftypes.NewValue(at.Type(), tftypes.UnknownValue)
			state, err := tfprotov6.NewDynamicValue(t, tftypes.NewValue(t, values))
			resp.PlannedState = &state
			return err
		}
	}
	return nil
}
