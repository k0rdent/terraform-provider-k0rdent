package provider

import (
	"context"
	"reflect"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// createTokenAttribute is the durable create token's attribute name.
const createTokenAttribute = "create_token"

// adoptOnlyAttribute controls recovery without creation on the ordinary managed resource.
const adoptOnlyAttribute = "adopt_only"

// adoptOnlySchemaAttribute makes absence a clean no-op and provenance a
// precondition for recording an existing cluster.
func adoptOnlySchemaAttribute() schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional: true,
		MarkdownDescription: "Adopt an existing cluster by `create_token` without ever creating one. " +
			"Requires a non-empty `create_token` and `on_create_timeout = \"keep\"`. The no-write apply " +
			"requires an untainted row or no prior state. `keep` leaves a failed create untainted. " +
			"Use the `" + ResourceName(clusterDataSourceSuffix+"s") + "` lookup with import and " +
			"resource `for_each`, as the recovery guide shows, so absence plans no managed instance. An exact " +
			"match records the platform UID and current state, including `creating` and `failed`. The apply doesn't " +
			"send platform writes or wait for an operation to settle. The plan keeps the observed values " +
			"and warns about configured changes, including a different `cluster_type` version. " +
			"Missing or different provenance is refused. A later destroy uses the recorded UID, so a " +
			"replacement under the same id is never adopted or deleted.",
	}
}

// createTokenNonBlankValidator rejects blank provenance without changing any
// nonblank byte, since the platform tag comparison is exact.
func createTokenNonBlankValidator() validator.String {
	return stringvalidator.RegexMatches(regexp.MustCompile(`\S`), "must contain at least one non-whitespace character")
}

// createTokenSchemaAttribute declares `create_token`. It is provenance, not a
// credential, so the platform can return it as a tag after the runner is gone.
// Write-only keeps it out of plan and state. Configuration supplies it on every
// run, which is how a later Create can ask the existing 409 readback whether
// this is the same intended creation.
func createTokenSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		WriteOnly:  true,
		Validators: []validator.String{createTokenNonBlankValidator()},
		MarkdownDescription: "An optional durable token that proves a cluster create belongs to this " +
			"configuration. Generate it before the first apply and pass the same value on every retry. " +
			"The provider sends it in its own `terraform-provider-k0rdent/create-token` tag instead of " +
			"making a per-call random token. If a runner dies after the platform accepts a create and " +
			"before Terraform saves state, the next apply reads the configured `id` in the configured " +
			"`region` and `project` and adopts the cluster only when this token exactly matches. It " +
			"records the platform UID, and a missing or different token is refused. A supplied empty or " +
			"whitespace-only string is refused rather than silently reverting to a per-call token.\n\n" +
			"A run interrupted while the create waits, such as by a CI cancel or a job timeout, records the " +
			"cluster untainted with the last state it read, as `on_create_timeout = \"keep\"` does for a " +
			"timeout. So the next apply waits for the same cluster rather than replacing it. A failed create " +
			"still errors and leaves the UID in tainted state unless `on_create_timeout = \"keep\"`. An " +
			"adopt-only apply can record a matching `failed` cluster after a runner dies before saving state.\n\n" +
			"This is proof of provenance, not a secret credential. The platform returns the tag on reads. " +
			"Terraform passes the value to Create on each run but never writes it to plan or state. Use " +
			"an ephemeral input variable so a saved plan's apply also receives it without persisting the " +
			"plan file. Removing this attribute affects only future creates. An existing cluster keeps " +
			"its tag. Never sent except in that tag.",
	}
}

// tokenCreateKey marks a row whose cluster this provider created or adopted
// under a durable create token, so a destroy, which has no configuration,
// knows too.
const tokenCreateKey = "token_create"

func recordTokenCreate(ctx context.Context, private privateWriter) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	return private.SetKey(ctx, tokenCreateKey, []byte("true"))
}

// recoversUnattended says a plan, an apply and the adopt-then-destroy flow
// recover this row, as they do for a kept create or one under a create token.
// Its advice then names no `-replace`, `untaint` or `import`.
func recoversUnattended(ctx context.Context, private privateState, onCreateTimeout types.String) bool {
	if onCreateTimeout.ValueString() == createTimeoutKeeps {
		return true
	}
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return false
	}
	raw, diags := private.GetKey(ctx, tokenCreateKey)
	return !diags.HasError() && string(raw) == "true"
}

// markTokenCreate marks a row whose cluster carries the configuration's
// create token, as a create under it does. A cluster an earlier provider made
// under a token has no mark, and create_token is write-only, so an apply that
// has the configuration is the one place to learn it. Nothing is reported:
// without the mark the advice is only the default one.
func (r *clusterResource) markTokenCreate(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, state clusterModel) {
	var token types.String
	held := heldUID(ctx, req.Private)
	if held == "" || recoversUnattended(ctx, req.Private, types.StringNull()) || r.meta == nil || r.meta.Client == nil ||
		req.Config.Schema == nil || req.Config.GetAttribute(ctx, path.Root(createTokenAttribute), &token).HasError() || token.IsNull() || token.IsUnknown() {
		return
	}
	var ignored diag.Diagnostics
	target, ok := resolveScope(r.meta, state.Region, state.Project, &ignored)
	if !ok {
		return
	}
	got, err := r.meta.Client.GetClusterWithResponse(ctx, target.region, target.project, state.ID.ValueString(), nil)
	if err != nil || got.JSON200 == nil || uidOf(got.JSON200.Uid) != held ||
		createTokenOf(presentMap(got.JSON200.Tags)) != token.ValueString() {
		return
	}
	resp.Diagnostics.Append(recordTokenCreate(ctx, resp.Private)...)
}
