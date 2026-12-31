package realapi

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const HardwareCatalogProof = fullEverything + "-catalog-content"

func (w walkthroughRun) proveCatalog(ctx context.Context, api *k0rdent.ClientWithResponses, plan savedPlan) (string, error) {
	typ := text(plan.Variables["cluster_type"].Value)
	pin, err := uuid.Parse(text(plan.Variables["cluster_type_version"].Value))
	if typ == "" || err != nil {
		return "", fail("the hardware walkthrough has no pinned cluster type version")
	}
	var history k0rdent.ClusterTypeVersionPage
	if readErr := getInto(ctx, &history, func(ctx context.Context) (*http.Response, error) {
		status := k0rdent.ClusterTypeVersionStatusAvailable
		// With no paging parameters the API returns the entire version history.
		return api.ListClusterTypeVersions(ctx, w.pick.Region, typ, &k0rdent.ListClusterTypeVersionsParams{Status: &status})
	}); readErr != nil {
		return "", fail("could not read the available versions of cluster type %s: %v", typ, readErr)
	}
	want, err := catalogVersions(ctx, api, w.pick.Region, typ, history.Versions)
	if err != nil {
		return "", err
	}
	if _, ok := want[pin.String()]; !ok {
		return "", fail("pinned version %s is missing from the available versions of %s", pin, typ)
	}
	out := object(plan.Outputs["cluster_type"].After)
	if text(out["id"]) != typ || text(out["in_use"]) != fmt.Sprintf("version %s, pinned", pin) || !maps.Equal(object(out["versions"]), want) {
		return "", fail("cluster_type output disagrees with the available versions or the pinned version of %s. API version IDs are %v", typ, slices.Sorted(maps.Keys(want)))
	}
	return fmt.Sprintf("%s lists %d available versions and pins %s", typ, len(want), pin), nil
}

func catalogVersions(ctx context.Context, api *k0rdent.ClientWithResponses, region, typ string, rows []k0rdent.ClusterTypeVersion) (map[string]any, error) {
	want := make(map[string]any, len(rows))
	for _, row := range rows {
		id := pointed(row.VersionId)
		if id == uuid.Nil || row.Version == nil || row.Status != k0rdent.ClusterTypeVersionStatusAvailable || want[id.String()] != nil {
			return nil, fail("cluster type %s returned an incomplete, unavailable or duplicate version", typ)
		}
		var detail k0rdent.ClusterType
		if err := getInto(ctx, &detail, func(ctx context.Context) (*http.Response, error) {
			return api.GetClusterTypeVersion(ctx, region, typ, id)
		}); err != nil {
			return nil, fail("could not read cluster type %s version %s: %v", typ, id, err)
		}
		if pointed(detail.VersionId) != id || pointed(detail.Version) != *row.Version || detail.Status != row.Status {
			return nil, fail("cluster type %s version %s differs between the list and the version detail", typ, id)
		}
		kube := "not given"
		if detail.K8s != nil {
			kube = cmp.Or(detail.K8s.K0sVersion, kube)
		}
		want[id.String()] = fmt.Sprintf("version %d, Kubernetes %s", *row.Version, kube)
	}
	return want, nil
}

func (w walkthroughRun) proveFullWalkthrough(ctx context.Context, dir, file string) error {
	r := w.runner
	raw, err := r.output(dir, tfAction{operation: tfShow, file: file})
	if err != nil {
		return err
	}
	plan, err := readSavedPlan(raw)
	if err != nil {
		return err
	}
	api, err := walkthroughClient(r.env)
	if err != nil {
		return err
	}
	detail, err := w.proveCatalog(ctx, api, plan)
	if err != nil {
		r.failStep(HardwareCatalogProof, err)
		return err
	}
	r.passPoolStep(HardwareCatalogProof, detail)
	if w.build["cluster"] {
		if recordErr := w.recordClusterInstances(ctx, api, plan); recordErr != nil {
			r.failStep(fullEverything+"-cluster-instances", recordErr)
			return recordErr
		}
	}
	if !w.build["vpc_peering"] {
		return nil
	}
	detail, err = w.provePeering(ctx, dir, plan)
	if err != nil {
		r.failStep(HardwarePeeringProof, err)
		return err
	}
	r.passPoolStep(HardwarePeeringProof, detail)
	return nil
}

// The initial project inventory can be empty or contain another run's hosts.
// Read this walkthrough's cluster through each side's recorder before destroy.
// The full example's instance-group data source only reads group-owned hosts.
func (w walkthroughRun) recordClusterInstances(ctx context.Context, api *k0rdent.ClientWithResponses, plan savedPlan) error {
	state := lateValues{plan: plan}
	uid, err := uuid.Parse(text(state.current(resourceName(clusterAddress))["uid"]))
	if err != nil || uid == uuid.Nil {
		return fail("the hardware walkthrough has no cluster UID to list instances for")
	}
	hosts, err := readLateHosts(ctx, api, w.pick.Region, w.pick.Project, uid.String(), &uid)
	if err != nil {
		return fmt.Errorf("record cluster instances: %w", err)
	}
	// The platform can omit hosts, as in checkClusterHosts. The fake must
	// supply cluster-owned rows so the comparison has their field shapes.
	if w.mode == hwFake && len(hosts) == 0 {
		return fail("the walkthrough cluster has no instances in the recording")
	}
	return nil
}
