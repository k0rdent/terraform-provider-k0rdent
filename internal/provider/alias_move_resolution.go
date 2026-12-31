package provider

import (
	"cmp"
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

var aliasResolutionKey = privateKey[aliasResolution]{"resolve_alias_move", "that a resource stays after a stopped move"}

type aliasResolution struct {
	PlanProcess string
	StateOnly   bool
	UID, StopID string
}

// Core saves planned private data only when there is a change. Plan a
// state-only update after the resource's replacement checks have finished.
func planAliasMoveResolution(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest, resp *tfprotov6.PlanResourceChangeResponse, resourceType func() tftypes.Type) error {
	private := rawPrivate(req.PriorPrivate)
	stopped, _ := aliasMoveStoppedKey.get(ctx, private)
	if !stopped || isNull(req.PriorState) || isNull(resp.PlannedState) || len(resp.RequiresReplace) != 0 || hasProtocolError(resp.Diagnostics) {
		return nil
	}
	typ := resourceType()
	if typ == nil {
		return nil
	}
	prior, err := req.PriorState.Unmarshal(typ)
	if err != nil {
		return err
	}
	planned, err := resp.PlannedState.Unmarshal(typ)
	if err != nil {
		return err
	}
	uid, err := aliasPlanUID(ctx, private, prior)
	if err != nil || uid == "" {
		return err
	}
	stopID, _ := aliasMoveIDKey.get(ctx, private)
	resolution := aliasResolution{
		PlanProcess: strconv.Itoa(os.Getpid()),
		StateOnly:   prior.Equal(planned),
		UID:         uid,
		StopID:      cmp.Or(stopID, "legacy"),
	}
	if resolution.StateOnly {
		marked, markErr := aliasStateOnlyPlan(typ, planned)
		if markErr != nil || marked == nil {
			return markErr
		}
		resp.PlannedState = marked
	}
	resp.PlannedPrivate, err = setPrivateValue(resp.PlannedPrivate, aliasResolutionKey.name, resolution)
	return err
}

func aliasPlanUID(ctx context.Context, private privateState, prior tftypes.Value) (string, error) {
	if uid := heldUID(ctx, private); uid != "" {
		return uid, nil
	}
	var fields map[string]tftypes.Value
	if err := prior.As(&fields); err != nil {
		return "", err
	}
	value, present := fields["uid"]
	if !present {
		value = fields["id"]
	}
	if value.IsNull() || !value.IsKnown() {
		return "", nil
	}
	var uid string
	err := value.As(&uid)
	return uid, err
}

// Leave identifiers known, including for consumers of the object's UID.
func aliasStateOnlyPlan(typ tftypes.Type, plan tftypes.Value) (*tfprotov6.DynamicValue, error) {
	var fields map[string]tftypes.Value
	if err := plan.As(&fields); err != nil {
		return nil, err
	}
	for _, name := range []string{nameState, nameStatus, previousSecretExpiresAtAttribute} {
		if value, exists := fields[name]; exists {
			fields[name] = tftypes.NewValue(value.Type(), tftypes.UnknownValue)
			marked, err := tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, fields))
			return &marked, err
		}
	}
	return nil, nil
}

func (m *Meta) stampAliasResolution(ctx context.Context, name string, private []byte) {
	resolution, marked := aliasResolutionKey.get(ctx, rawPrivate(private))
	if !marked || m == nil || m.command == "" {
		return
	}
	root, dir := m.aliasObject(resolution.UID, strings.TrimPrefix(name, ResourcePrefix()))
	stampAliasFact(root, dir, aliasResolving, resolution.PlanProcess, resolution.StopID)
}

func completeAliasMove(ctx context.Context, meta *Meta, server tfprotov6.ProviderServer, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	resolution, marked := aliasResolutionKey.get(ctx, rawPrivate(req.PlannedPrivate))
	if !marked || isNull(req.PriorState) || isNull(req.PlannedState) {
		return server.ApplyResourceChange(ctx, req)
	}
	kind := strings.TrimPrefix(req.TypeName, ResourcePrefix())
	canResolve := !meta.aliasKeepsObject(resolution.UID, kind, resolution.PlanProcess, resolution.StopID)
	var resp *tfprotov6.ApplyResourceChangeResponse
	var err error
	if resolution.StateOnly {
		resp = &tfprotov6.ApplyResourceChangeResponse{
			NewState: req.PriorState, NewIdentity: req.PlannedIdentity,
			Private: req.PlannedPrivate,
		}
	} else {
		resp, err = server.ApplyResourceChange(ctx, req)
	}
	if err == nil && resp != nil {
		ok := !hasProtocolError(resp.Diagnostics)
		resp.Private = resolvedAliasPrivate(resp.Private, canResolve && ok)
		if ok && !canResolve {
			resp.Diagnostics = append(resp.Diagnostics, &tfprotov6.Diagnostic{
				Severity: tfprotov6.DiagnosticSeverityWarning,
				Summary:  "Two provider aliases still hold the same object",
				Detail: "The stopped move stays in state while both addresses hold the object. Choose the address to keep, remove the other resource block, and run " +
					shellCommands("terraform state rm '<unwanted address>'") + ". Run terraform apply to clear the stopped move.",
			})
		}
	}
	return resp, err
}

func resolvedAliasPrivate(private []byte, canResolve bool) []byte {
	if canResolve {
		return withoutPrivateKeys(private, aliasResolutionKey.name, aliasMoveStoppedKey.name, aliasMoveIDKey.name,
			aliasClaimFailedKey.name, movingKey.name, movingRemovedKey.name, movingDeposedKey.name)
	}
	return withoutPrivateKeys(private, aliasResolutionKey.name)
}
