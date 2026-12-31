package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

type poolCatalog struct {
	snapshot template.ClusterType
	typeID   string
	pin      string
	readErr  error
}

type poolCatalogPlanReadKey struct{}

type poolCatalogPlanRead struct {
	failedRef string
	failedErr error
	// refused is why the platform wouldn't create anything with each reference read.
	refused map[string]string
}

func (r *poolCatalogPlanRead) noteFailure(ref string, err error) {
	if apiErr, answered := errors.AsType[*k0rdent.APIError](err); r != nil && answered && apiErr.IsServiceNotFound() {
		r.refused[ref] = "has no available version by that reference"
	}
}

func (r *poolCatalogPlanRead) noteStatus(ref string, status k0rdent.ClusterTypeVersionStatus) {
	if r != nil && (status == k0rdent.ClusterTypeVersionStatusDraft || status == k0rdent.ClusterTypeVersionStatusDeprecated) {
		r.refused[ref] = fmt.Sprintf("reports that version as `%s`", status)
	}
}

// A cluster's metadata and bounds checks share one attempt in ModifyPlan.
func withPoolCatalogPlanRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, poolCatalogPlanReadKey{}, &poolCatalogPlanRead{refused: map[string]string{}})
}

func readPoolCatalog(ctx context.Context, meta *Meta, region, configured types.String) (poolCatalog, bool) {
	if meta == nil || meta.Client == nil || meta.Client.ClientInterface == nil {
		return poolCatalog{}, false
	}
	ref, ok := clusterTypeSentPath(configured.ValueString())
	catalogRegion, valid := clusterTypeURIRegion(ref)
	if !ok || !valid || catalogRegion != region.ValueString() {
		return poolCatalog{}, false
	}
	planRead, tracked := ctx.Value(poolCatalogPlanReadKey{}).(*poolCatalogPlanRead)
	if tracked && planRead != nil && planRead.failedRef == ref {
		return poolCatalog{readErr: planRead.failedErr}, false
	}
	// Fetch under the memo's lock so concurrent plans share a single
	// successful read of the reference. A failed read can be tried again.
	id, pin := refTypeAndVersion(ref)
	var readErr error
	ct, ok := meta.poolCatalogs.get(ref, func() (template.ClusterType, bool) {
		ct, err := readPoolSnapshot(ctx, meta.clusterTypeScope().Client, catalogRegion, id, pin)
		readErr = err
		planRead.noteFailure(ref, err)
		return ct, ct.NodePools != nil
	})
	planRead.noteStatus(ref, ct.Status)
	if !ok && planRead != nil {
		planRead.failedRef = ref
		planRead.failedErr = readErr
	}
	return poolCatalog{ct, id, pin, readErr}, ok
}

// A catalog data source may already have read the same available snapshot
// before the resource that consumes its self_link plans.
func (m *Meta) rememberPoolCatalog(ct template.ClusterType) {
	if ct.Status != k0rdent.ClusterTypeVersionStatusAvailable || ct.SelfLink == nil || ct.NodePools == nil {
		return
	}
	ref, ok := clusterTypeSentPath(*ct.SelfLink)
	if !ok {
		return
	}
	m.poolCatalogs.get(ref, func() (template.ClusterType, bool) { return ct, true })
}

func readPoolSnapshot(ctx context.Context, reader template.Reader, region, id, pin string) (template.ClusterType, error) {
	if pin == "" {
		ct, _, err := reader.GetClusterType(ctx, region, id)
		if err == nil && ct.Status != k0rdent.ClusterTypeVersionStatusDraft && ct.Status != k0rdent.ClusterTypeVersionStatusDeprecated {
			return *ct, nil
		}
		return template.ClusterType{}, err
	}
	version, err := uuid.Parse(pin)
	if err != nil {
		return template.ClusterType{}, err
	}
	ct, err := reader.GetClusterTypeVersion(ctx, region, id, version)
	if err != nil {
		return template.ClusterType{}, err
	}
	return ct, nil
}

// warnRefusedClusterType warns about a create that the platform would refuse for
// its cluster type. It only repeats what this plan already read. An error would
// stop `terraform destroy`, which plans the configuration first.
func warnRefusedClusterType(ctx context.Context, plan tfsdk.Plan, diags *diag.Diagnostics) {
	planRead, tracked := ctx.Value(poolCatalogPlanReadKey{}).(*poolCatalogPlanRead)
	var configured types.String
	if !tracked || plan.GetAttribute(ctx, path.Root(nameClusterType), &configured).HasError() {
		return
	}
	ref, _ := clusterTypeSentPath(configured.ValueString())
	refused, found := planRead.refused[ref]
	if !found {
		return
	}
	diags.AddAttributeWarning(path.Root(nameClusterType), "The platform would refuse this cluster type",
		redactDiagnosticText(fmt.Sprintf("The platform %s: %s. A new cluster needs an available version, so the apply would fail and create nothing. "+
			"Set `cluster_type` to the `self_link` of the `%s` data source, then plan again. `terraform destroy` isn't affected.",
			refused, ref, ResourceName(clusterTypeDataSourceSuffix))))
}
