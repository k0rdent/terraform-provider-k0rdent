package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

type replacementReferences struct {
	Type   string           `json:"type,omitempty"`
	Groups []referenceGroup `json:"groups,omitempty"`
}

type referenceGroup struct {
	ID      string `json:"id"`
	Created bool   `json:"created,omitempty"`
}

func (refs replacementReferences) encode() string {
	if refs.Type == "" && len(refs.Groups) == 0 {
		return ""
	}
	encoded, err := json.Marshal(refs)
	if err != nil { // Strings and booleans always encode.
		return ""
	}
	return string(encoded)
}

func (m *Meta) referenceGroups(next plannedID, kind string, ids map[string]struct{}) []referenceGroup {
	var groups []referenceGroup
	for _, id := range sortedKeys(ids) {
		at := plannedID{kind: kind, region: next.region, project: next.project, id: id}
		groups = append(groups, referenceGroup{ID: id, Created: m.plannedIDs.creates(at)})
	}
	return groups
}

func (r *clusterResource) replacementNeeds(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, next plannedID) string {
	var groups types.List
	ids := map[string]struct{}{}
	if !config.GetAttribute(ctx, path.Root(nameSecurityGroups), &groups).HasError() {
		for _, elem := range groups.Elements() {
			if id, ok := elem.(types.String); ok && id.ValueString() != "" {
				ids[id.ValueString()] = struct{}{}
			}
		}
	}
	return replacementReferences{plannedString(ctx, plan, nameClusterType), r.meta.referenceGroups(next, securityGroupResourceSuffix, ids)}.encode()
}

func (r *clusterResource) unmetReplacement(ctx context.Context, next plannedID, needs string) (createRefusal, error) {
	var refs replacementReferences
	if err := json.Unmarshal([]byte(needs), &refs); err != nil {
		return createRefusal{}, err
	}
	return unmetReferenceGroups(ctx, next.target(), "security group", refs.Groups, func(id string) stateRead[securitygroup.Group] {
		return securityGroupReader(r.meta, next.target(), id)
	}, func(g *securitygroup.Group) string { return stateString(g.State) })
}

func (r *clusterResource) unmetReplacementClusterType(ctx context.Context, next plannedID, needs string) (createRefusal, error) {
	var refs replacementReferences
	if err := json.Unmarshal([]byte(needs), &refs); err != nil {
		return createRefusal{}, err
	}
	return r.meta.unmetClusterType(ctx, next, refs.Type)
}

func unmetReferenceGroups[G any](ctx context.Context, target clusterTarget, kind string, refs []referenceGroup,
	read func(string) stateRead[G], state func(*G) string) (createRefusal, error) {
	for _, ref := range refs {
		if ref.Created {
			continue
		}
		live := lookupCreate(ctx, read(ref.ID), func(g *G) createLookup { return createLookup{state: state(g)} })
		if live.failed() {
			return createRefusal{}, lookupError(live)
		}
		if !live.found || goingAway(live.state) {
			problem := "does not exist"
			if live.found {
				problem = "is being deleted"
			}
			return createRefusal{
				Summary: "Destination " + kind + " not found",
				Detail: fmt.Sprintf("The %s %q %s in project %q of region %q. Create the %s or fix its ID, then apply again.",
					kind, ref.ID, problem, target.project, target.region, kind),
			}, nil
		}
	}
	return createRefusal{}, nil
}

func missingCatalogReference(kind, ref, region string) createRefusal {
	return createRefusal{
		Summary: "Destination " + kind + " not found",
		Detail: fmt.Sprintf("The %s %q does not exist in region %q. Choose an available %s, then apply again.",
			kind, ref, region, kind),
	}
}

func (m *Meta) unmetClusterType(ctx context.Context, next plannedID, configured string) (createRefusal, error) {
	ref, ok := clusterTypeSentPath(configured)
	if !ok {
		return createRefusal{}, nil
	}
	id, pin := refTypeAndVersion(ref)
	catalog := m.clusterTypeScope().Client
	var snapshot *template.ClusterType
	var err error
	if pin == "" {
		snapshot, _, err = catalog.GetClusterType(ctx, next.region, id)
	} else {
		version, parseErr := uuid.Parse(pin)
		if parseErr != nil {
			return createRefusal{}, parseErr
		}
		pinned, readErr := catalog.GetClusterTypeVersion(ctx, next.region, id, version)
		snapshot, err = &pinned, readErr
	}
	if errors.Is(err, k0rdent.ErrNotFound) {
		return createRefusal{
			Summary: "Destination cluster type not found",
			Detail:  fmt.Sprintf("No available cluster type matches %q in region %q. Fix the reference, then apply again.", ref, next.region),
		}, nil
	}
	if err != nil {
		return createRefusal{}, err
	}
	if snapshot.Status != k0rdent.ClusterTypeVersionStatusDraft && snapshot.Status != k0rdent.ClusterTypeVersionStatusDeprecated {
		return createRefusal{}, nil
	}
	if pin == "" {
		// API 1.3.1 can report the literal head. Unpinned creates bind the newest available version.
		status := k0rdent.ClusterTypeVersionStatusAvailable
		params := k0rdent.ListClusterTypeVersionsParams{Status: &status}
		history, err := catalog.ListClusterTypeVersions(ctx, next.region, id, &params)
		if err != nil || len(history.Versions) > 0 {
			return createRefusal{}, err
		}
	}
	return createRefusal{
		Summary: "Destination cluster type is unavailable",
		Detail: fmt.Sprintf("The cluster type %q is %q in region %q. Choose an available cluster type, then apply again.",
			ref, snapshot.Status, next.region),
	}, nil
}
