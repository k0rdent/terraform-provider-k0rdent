package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func durableCreateTokenAttribute(name string, adoptsExisting bool) schema.StringAttribute {
	recovery := "If a new create after state loss finds an existing " + name + " under an explicit or derived ID, apply gives its import command. " +
		"An accepted create already held in state can instead be untainted and resumed when its recorded evidence permits."
	if adoptsExisting {
		recovery = "If a new create after state loss finds an existing " + name + ", the original token can recover it without import. " +
			"The provider checks the returned UID consistently, along with scope, the exact token and applicable claim inputs. A token alone cannot identify the original UID. A successful adoption verifies the new receipt on a fresh read. Cleanup skips a copy with a superseded receipt."
	}
	return schema.StringAttribute{
		Optional: true, WriteOnly: true,
		Validators: []validator.String{createTokenNonBlankValidator()},
		MarkdownDescription: "An optional token that links a retry to its first " + name + " create. Use a new token for each new object across all states and workspaces, including after a destroy. " +
			"Include `each.key` or `count.index` for repeated instances. Generate the token before the first apply. Save it with the object's configuration, for example in your pipeline's deployment record. Reuse that value on every retry. " +
			"When `id` is omitted, the provider derives a stable `tf-` ID from the token and the configured scope. " + recovery +
			" Terraform keeps the token out of the plan and state. Use an ephemeral input variable for a saved plan. " +
			"Adding a token to a resource already held in state keeps its existing ID.",
	}
}

// withRecoveryText adds what recovering an interrupted create updates,
// refuses and warns about.
func withRecoveryText(a schema.StringAttribute, text string) schema.StringAttribute {
	a.MarkdownDescription += "\n\n" + text
	return a
}

func planDerivedCreateID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, scope derivedIDScope) string {
	target := scope.target
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || target.region == "" || target.project == "" {
		return ""
	}
	var id types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("id"), &id)...)
	if resp.Diagnostics.HasError() || !id.IsNull() {
		return ""
	}
	token := configuredCreateToken(ctx, req.Config, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() && token.ValueString() != "" {
		derived := scope.derive(token.ValueString())
		if planHeldDerivedID(ctx, req, resp, meta, scope, derived) {
			resp.Diagnostics.Append(plannedDerivedIDKey.set(ctx, resp.Private, derived)...)
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), types.StringValue(derived))...)
			if !resp.Diagnostics.HasError() {
				return derived
			}
		}
	}
	return ""
}

func planScopedDerivedCreateID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, resourceType string) (clusterTarget, string) {
	planHeldRow(ctx, req, resp, meta, resourceType)
	if target, _, ok := plannedTargetWithUnknownID(ctx, meta, resp.Plan, true); ok {
		return target, planDerivedCreateID(ctx, req, resp, meta, derivedIDScope{target, resourceType})
	}
	return clusterTarget{}, ""
}

func matchesDerivedPlanID(ctx context.Context, config tfsdk.Config, target clusterTarget, resourceType, plannedID string) bool {
	var id types.String
	if config.GetAttribute(ctx, path.Root("id"), &id).HasError() || !id.IsNull() {
		return false
	}
	var ds diag.Diagnostics
	token := configuredCreateToken(ctx, config, &ds).ValueString()
	return !ds.HasError() && token != "" && plannedID == (derivedIDScope{target, resourceType}).derive(token)
}

type scopedCreateTarget struct {
	meta         *Meta
	target       clusterTarget
	resourceType string
	tagged       bool
}

func scopedCreateKey(ctx context.Context, config tfsdk.Config, plannedID types.String, scope scopedCreateTarget, ds *diag.Diagnostics) (createKey, bool) {
	meta, target, resourceType, tagged := scope.meta, scope.target, scope.resourceType, scope.tagged
	token := configuredCreateToken(ctx, config, ds)
	if ds.HasError() {
		return createKey{}, false
	}
	if token.IsNull() {
		return checkedCreateKey(plannedID, tagged, strings.ReplaceAll(resourceType, "_", " "), ds)
	}
	if strings.TrimSpace(token.ValueString()) == "" {
		ds.AddAttributeError(path.Root(createTokenAttribute), "Create needs a known create token",
			"Pass the non-empty `create_token` when applying. No create request was sent.")
		return createKey{}, false
	}
	var configuredID types.String
	ds.Append(config.GetAttribute(ctx, path.Root("id"), &configuredID)...)
	if ds.HasError() {
		return createKey{}, false
	}
	if !configuredID.IsNull() {
		return explicitTokenCreateKey(configuredID, token.ValueString(), resourceType, tagged, ds)
	}
	derivedScope := derivedIDScope{target, resourceType}
	id := derivedScope.derive(token.ValueString())
	if refuseHeldDerivedCreateID(meta, derivedScope, id, ds) {
		return createKey{}, false
	}
	if planned := plannedID.ValueString(); planned != "" && planned != id {
		ds.AddAttributeError(path.Root(createTokenAttribute), "The create token derives a different ID from the saved plan",
			"Apply with the original token and scope, or make a fresh plan. No create request was sent.")
		return createKey{}, false
	}
	reservation, ok := reserveCreatingDerivedID(meta, resourceType, id, ds)
	if !ok {
		return createKey{}, false
	}
	key := createKey{id: id, derived: true, durableToken: true, reservation: reservation}
	if tagged {
		key.token = token.ValueString()
	}
	return key, true
}

func explicitTokenCreateKey(id types.String, token, resourceType string, tagged bool, ds *diag.Diagnostics) (createKey, bool) {
	kind := strings.ReplaceAll(resourceType, "_", " ")
	if id.ValueString() == "" {
		ds.AddAttributeError(path.Root("id"), "Create needs a known ID",
			"Provide the configured ID when applying. No create request was sent.")
		return createKey{}, false
	}
	if !tagged {
		return checkedCreateKey(id, false, kind, ds)
	}
	receipt, err := randomHex(16)
	if err != nil {
		ds.AddError("Could not make a create receipt", "The system's random source could not supply a receipt for this "+kind+". No create request was sent. "+err.Error())
		return createKey{}, false
	}
	return createKey{id: id.ValueString(), token: token, durableToken: true, explicitReceipt: receipt}, true
}

func claimedCreateReader[T any](read stateRead[T], key createKey, made createdAs, identity func(*T) (id, uid, remoteToken string)) stateRead[T] {
	return func(ctx context.Context) (*T, *http.Response, []byte, error) {
		got, response, body, err := read(ctx)
		if err != nil || got == nil && !isNotFound(response, body) {
			return got, response, body, err
		}
		if got != nil {
			id, uid, token := identity(got)
			if matchesClaimedCreate(key, made, id, uid, token) {
				return got, response, body, nil
			}
		}
		return nil, response, body, errors.New("the object no longer matches the claimed ID, UID and create proof")
	}
}

func addClaimProvisionError(ds *diag.Diagnostics, kind, resourceName, importID, summary string, err error) {
	if refusedByPlatform(err) || failedWhenStopped(err) {
		advice := fmt.Sprintf("No state was recorded. To manage or remove the failed %s, import it, %s:\n\n    terraform import <address> %s",
			kind, addressHint(resourceName), importID)
		addAdvisedError(ds, summary, advice, err)
		return
	}
	addWaitError(ds, summary, err)
	warnClaimOnPlatformError(ds, nil, err)
}

func warnClaimOnPlatformError(ds *diag.Diagnostics, response *http.Response, err error) {
	var api *k0rdent.APIError
	var transport net.Error
	switch {
	case refusedByPlatform(err), failedWhenStopped(err):
		return
	case errors.As(err, &api):
		if api.StatusCode == http.StatusTooManyRequests || api.StatusCode >= 500 {
			warnClaimRetry(ds)
		}
	case response != nil:
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			warnClaimRetry(ds)
		}
	case stillRunning(err), waitInterrupted(err), errors.As(err, &transport):
		warnClaimRetry(ds)
	}
}
