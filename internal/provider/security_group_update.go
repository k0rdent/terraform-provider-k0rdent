package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func (u *securityGroupUpdate) prepareTags(ctx context.Context, prior securityGroupModel, private privateState, diags *diag.Diagnostics) bool {
	if u.metadata.Tags == nil {
		return true
	}
	id := prior.ID.ValueString()
	var tags map[string]any
	current := readTagUpdateTarget(ctx, securityGroupKind, id, withExactTags(u.read, &tags), diags)
	if current == nil || !confirmUpdateIdentity(ctx, private, securityGroupKind, id, diags,
		func(context.Context) (string, string, bool, diag.Diagnostics) {
			return current.Id, uidOf(current.Uid), true, nil
		}) {
		return false
	}
	u.tags = mergeGroupTags(tags, stringElements(prior.metadata().sent()), *u.metadata.Tags)
	return true
}

// withExactTags stores each response's original tags in tags, including nested
// values. The client decodes freeform numbers as float64, so updates need the
// original representation to send the map back unchanged.
func withExactTags(read stateRead[securitygroup.Group], tags *map[string]any) stateRead[securitygroup.Group] {
	return func(ctx context.Context) (*securitygroup.Group, *http.Response, []byte, error) {
		group, resp, raw, err := read(ctx)
		if err == nil && group != nil {
			var answer struct{ Tags map[string]any }
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			err = decoder.Decode(&answer)
			*tags = answer.Tags
		}
		return group, resp, raw, err
	}
}

// PATCH replaces the whole map. Apply only the planned edits to the last
// verified read. Ownership tags always come from that read. The API has no
// conditional write to protect changes made after that read.
func mergeGroupTags(current map[string]any, prior, planned map[string]string) *map[string]any {
	if current == nil {
		current = map[string]any{}
	}
	for key := range prior {
		if _, keep := planned[key]; !keep && !isOwnershipTag(key) {
			delete(current, key)
		}
	}
	for key, value := range planned {
		if !isOwnershipTag(key) && !isPair(prior, key, value) {
			current[key] = value
		}
	}
	return &current
}

type securityGroupUpdate struct {
	tags     *map[string]any
	metadata metadataFields
	// rules replaces both directions. Nil keeps the ones the group has.
	rules   *securitygroup.Rules
	read    stateRead[securitygroup.Group]
	claimed bool
}

func (r *securityGroupResource) patchSecurityGroup(ctx context.Context, target clusterTarget, id string, update securityGroupUpdate, diags *diag.Diagnostics) *securitygroup.Group {
	md, rules, read, claimed := update.metadata, update.rules, update.read, update.claimed
	busy := newBusyRetry("updateSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", id),
		read, securityGroupStates.state, string(k0rdent.SecurityGroupStateCreating), string(k0rdent.SecurityGroupStateUpdating)))
	body := securitygroup.UpdateRequest{Rules: rules}
	body.DisplayName, body.Description = md.DisplayName, md.Description
	body.Tags = update.tags
	var updated network.Response[securitygroup.Group]
	var err error
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		updated, err = managedWrite(ctx, func(ctx context.Context) (network.Response[securitygroup.Group], error) {
			return r.meta.networkScope().Client.UpdateSecurityGroup(ctx, target.region, target.project, id,
				body)
		})
		return rawWriteResult(updated, err)
	})
	if waitErr != nil {
		httpResp, body := updated.HTTPResult()
		busy.report(diags, "update the security group", httpResp, body, waitErr)
		if claimed {
			warnClaimOnPlatformError(diags, nil, waitErr)
		}
		return nil
	}
	if err != nil || updated.GetJSON200() == nil {
		httpResp, body := updated.HTTPResult()
		addAPIError(diags, "update the security group", httpResp, body, err)
		if claimed {
			warnClaimOnPlatformError(diags, httpResp, err)
		}
		return nil
	}
	rendered, err := securityGroupStates.awaitObservation(ctx, r.meta.Wait, securityGroupChange, read)
	if err != nil {
		addWaitError(diags, securityGroupSettleFailure, err)
		return nil
	}
	// Keep the final ownership check, but a later render belongs to another writer.
	current, ds := readObject(ctx, securityGroupKind, read)
	diags.Append(ds...)
	if current == nil {
		if !diags.HasError() {
			diags.AddError("The security group disappeared during the update", fmt.Sprintf("Reading %q after the change answered 404.", id))
		}
		return nil
	}
	return rendered
}
