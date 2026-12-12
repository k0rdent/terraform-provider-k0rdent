package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func releasedInputs[T any](k stateKind[T], body T) bool {
	state, ok := k.state(body)
	return ok && slices.Contains(k.released, state)
}

func heldThroughTeardown[V attr.Value](released, blank bool, read, prior V) (value V, held bool) {
	if released && blank && !prior.IsNull() && !prior.IsUnknown() && !prior.Equal(read) {
		return prior, true
	}
	return read, false
}

var releasedKey = privateKey[bool]{"released_inputs", "the released inputs"}

func recordReleased(ctx context.Context, private privateWriter, held bool) diag.Diagnostics {
	if held {
		return releasedKey.set(ctx, private, true)
	}
	return releasedKey.clear(ctx, private)
}

func wasReleased(ctx context.Context, private privateState) bool {
	held, _ := releasedKey.get(ctx, private)
	return held
}

func vpcTeardownKey(target clusterTarget, id string) string {
	return target.region + "/" + target.project + "/" + id
}

func (m *vpcTeardownMemo) record(target clusterTarget, id string, held bool) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := vpcTeardownKey(target, id)
	if !held {
		delete(m.ids, key)
		return
	}
	if m.ids == nil {
		m.ids = map[string]struct{}{}
	}
	m.ids[key] = struct{}{}
}

func (m *vpcTeardownMemo) held(target clusterTarget, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.ids[vpcTeardownKey(target, id)]
	return ok
}

func holdVPCThroughTeardown(meta *Meta, target clusterTarget, released bool, read, prior types.String) types.String {
	value, held := heldThroughTeardown(released, read.IsNull(), read, prior)
	vpcTeardownOf(meta).record(target, prior.ValueString(), held)
	return value
}

// An error here would stop the destroy too: the pre-destroy refresh is a plan.
func warnHeldVPCWrite(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest,
	resp *resource.ModifyPlanResponse, refs ...vpcReference) {
	if meta == nil || resp.Plan.Raw.IsNull() || resp.Plan.Raw.Equal(req.State.Raw) {
		return
	}
	var region, project types.String
	if resp.Plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root(nameProject), &project).HasError() {
		return
	}
	target, ok := knownTarget(meta, region, project)
	if !ok {
		return
	}
	for _, ref := range refs {
		var v types.String
		if resp.Plan.GetAttribute(ctx, path.Root(ref.attribute), &v).HasError() {
			continue
		}
		named, ok := known(v)
		if !ok {
			continue
		}
		at, id, ok := ref.resolve(target, named)
		if !ok || !vpcTeardownOf(meta).held(at, id) {
			continue
		}
		resp.Diagnostics.AddAttributeWarning(path.Root(ref.attribute),
			"VPC gone after its owner's teardown started",
			fmt.Sprintf("VPC %q in project %q of region %q is gone because its owner's teardown "+
				"started. Applying this plan will fail for this resource if the VPC is still gone "+
				"when the apply runs. Run `terraform destroy` to finish the teardown.", id, at.project, at.region))
	}
}

type vpcReference struct {
	attribute string
	resolve   func(local clusterTarget, value string) (clusterTarget, string, bool)
	missing   func(refusal *k0rdent.APIError, id string) bool
}

var (
	localVPC = vpcReference{"vpc",
		func(local clusterTarget, id string) (clusterTarget, string, bool) { return local, id, true },
		localVPCMissing}
	remoteVPC = vpcReference{nameRemoteVPC, remoteVPCTarget, remoteVPCMissing}
)

func localVPCMissing(refusal *k0rdent.APIError, id string) bool {
	return refusal.IsServiceNotFound() && strings.Contains(refusal.Message, fmt.Sprintf("not found: vpc %q", id))
}

func remoteVPCMissing(refusal *k0rdent.APIError, id string) bool {
	return refusal.StatusCode == http.StatusUnprocessableEntity &&
		strings.Contains(refusal.Message, fmt.Sprintf("remoteVpc %q not found", id))
}

func addMissingVPCError(diags *diag.Diagnostics, what apiCall, target clusterTarget,
	resp *http.Response, body []byte, local, remote string) bool {
	refusal, named := apiErrorOf(resp, body), []string{local, remote}
	for i, ref := range []vpcReference{localVPC, remoteVPC} {
		at, id, ok := ref.resolve(target, named[i])
		if !ok || id == "" || refusal == nil || !ref.missing(refusal, id) {
			continue
		}
		addDiagnosticHiding(diags, "", fmt.Sprintf("Could not %s because VPC %q doesn't exist", what, id),
			apiErrorDetailNext(refusal, fmt.Sprintf("VPC %q doesn't exist in project %q of "+
				"region %q. If its owner's teardown started, run `terraform destroy` to finish it. "+
				"Otherwise check the VPC id in `%s`.",
				id, at.project, at.region, ref.attribute)), diag.SeverityError)
		return true
	}
	return false
}

func vpcTeardownOf(m *Meta) *vpcTeardownMemo { return &m.caches.vpcTeardown }
