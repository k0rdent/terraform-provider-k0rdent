package provider

import (
	"context"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

type poolCatalog struct {
	snapshot template.ClusterType
	typeID   string
	pin      string
}

type poolCatalogPlanReadKey struct{}

type poolCatalogPlanRead struct {
	failedRef string
}

// A cluster's metadata and bounds checks share one attempt in ModifyPlan.
func withPoolCatalogPlanRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, poolCatalogPlanReadKey{}, &poolCatalogPlanRead{})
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
		return poolCatalog{}, false
	}
	// Fetch under the memo's lock so concurrent plans share a single
	// successful read of the reference. A failed read can be tried again.
	id, pin := refTypeAndVersion(ref)
	ct, ok := meta.poolCatalogs.get(ref, func() (template.ClusterType, bool) {
		ct := readPoolSnapshot(ctx, meta.clusterTypeScope().Client, catalogRegion, id, pin)
		return ct, ct.NodePools != nil
	})
	if !ok && planRead != nil {
		planRead.failedRef = ref
	}
	return poolCatalog{ct, id, pin}, ok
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

func readPoolSnapshot(ctx context.Context, reader template.Reader, region, id, pin string) template.ClusterType {
	if pin == "" {
		ct, _, err := reader.GetClusterType(ctx, region, id)
		if err == nil && ct.Status != k0rdent.ClusterTypeVersionStatusDraft && ct.Status != k0rdent.ClusterTypeVersionStatusDeprecated {
			return *ct
		}
		return template.ClusterType{}
	}
	version, err := uuid.Parse(pin)
	if err != nil {
		return template.ClusterType{}
	}
	ct, err := reader.GetClusterTypeVersion(ctx, region, id, version)
	if err != nil {
		return template.ClusterType{}
	}
	return ct
}
