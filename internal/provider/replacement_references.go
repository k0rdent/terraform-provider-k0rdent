package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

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
	return unmetGroups(ctx, next, "security group", refs.Groups, r.lookUpGroup(next))
}

func (r *clusterResource) unmetReplacementAtApply(ctx context.Context, next plannedID, needs string) (createRefusal, error) {
	var refs replacementReferences
	if err := json.Unmarshal([]byte(needs), &refs); err != nil {
		return createRefusal{}, err
	}
	if why, err := r.meta.unmetClusterType(ctx, next, refs.Type); err != nil || !why.none() {
		return why, err
	}
	return r.meta.awaitGroups(ctx, next, securityGroupResourceSuffix, "security group", refs.Groups, r.lookUpGroup(next))
}

func (r *clusterResource) lookUpGroup(next plannedID) lookUpReference {
	return func(ctx context.Context, id string) createLookup {
		return lookupCreate(ctx, securityGroupReader(r.meta, next.target(), id), func(g *securitygroup.Group) createLookup {
			return createLookup{state: stateString(g.State)}
		})
	}
}

type lookUpReference func(ctx context.Context, id string) createLookup

// unmetGroups judges the groups that the plan doesn't create.
func unmetGroups(ctx context.Context, next plannedID, kind string, refs []referenceGroup, look lookUpReference) (createRefusal, error) {
	for _, ref := range refs {
		if ref.Created {
			continue
		}
		if why, err := lacks(next.target(), kind, ref.ID, look(ctx, ref.ID)); err != nil || !why.none() {
			return why, err
		}
	}
	return createRefusal{}, nil
}

// awaitGroups judges every group right before the delete. All of them share one
// start time, so several missing groups wait no longer than one.
func (m *Meta) awaitGroups(ctx context.Context, next plannedID, suffix, kind string, refs []referenceGroup, look lookUpReference) (createRefusal, error) {
	start := time.Now()
	for _, ref := range refs {
		at := plannedID{kind: suffix, region: next.region, project: next.project, id: ref.ID}
		live, counts := m.awaitReference(ctx, start, at, ref.Created, func(ctx context.Context) createLookup { return look(ctx, ref.ID) })
		if !counts {
			continue
		}
		if why, err := lacks(next.target(), kind, ref.ID, live); err != nil || !why.none() {
			return why, err
		}
	}
	return createRefusal{}, nil
}

// awaitReference looks for an object that a replacement needs until it's there or
// its time since start is over. Terraform gives the delete half and that object's
// create no order, so the delete can come first. counts is false if the plan has
// a create for the object and nothing speaks against that create. One that isn't
// reached soon may be waiting for this delete, which has to go on then. A read
// that the platform didn't serve always counts, because the create meets the
// same outage once the old object is gone.
func (m *Meta) awaitReference(ctx context.Context, start time.Time, at plannedID, planned bool, look func(context.Context) createLookup) (live createLookup, counts bool) {
	window := m.Wait.ReferenceWindow
	for {
		if live = look(ctx); !live.absent() {
			return live, !planned || live.failed() && unserved(lookupError(live))
		}
		reached, limit := m.plannedIDs.creates(at), window
		switch {
		case reached:
			limit = 3 * window
		case planned:
			limit = window / 5
		}
		if time.Since(start) >= limit {
			return live, reached || !planned
		}
		if err := sleepOrCancel(ctx, window/10); err != nil {
			return createLookup{err: err}, true
		}
	}
}

// unserved reports whether err is a 5xx or a request that got no answer. Neither
// says anything about the object or about what the caller may read.
func unserved(err error) bool {
	var answer *k0rdent.APIError
	if errors.As(err, &answer) && answer.StatusCode != 0 {
		return answer.StatusCode >= http.StatusInternalServerError
	}
	var network net.Error
	return gatewayOrDrop(nil, err) || errors.As(err, &network)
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
