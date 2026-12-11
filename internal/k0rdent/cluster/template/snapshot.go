package template

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

var clusterTypeVersionRoute = k0rdent.Operations["getClusterTypeVersion"].Route()

type snapshotScope struct {
	region, id string
	version    *uuid.UUID
	number     *int32
}

// SnapshotRef identifies a cluster type version. Number can be set from its history row.
type SnapshotRef struct {
	ID     uuid.UUID
	Number *int32
}

// GetClusterType reads the current template of a cluster type and also returns
// the raw response. It fails when the reply identifies another cluster type or
// region.
func (c Reader) GetClusterType(ctx context.Context, region, id string, edits ...k0rdent.RequestEditorFn) (*ClusterType, behavior.Response, error) {
	scope := snapshotScope{region: region, id: id}
	return c.readTemplate(ctx, "getClusterType", scope, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetClusterType(ctx, region, id, edits...)
	})
}

// GetClusterTypeVersion reads one version snapshot of a cluster type template.
func (c Reader) GetClusterTypeVersion(ctx context.Context, region, id string, version uuid.UUID, edits ...k0rdent.RequestEditorFn) (ClusterType, error) {
	return c.ReadVersionSnapshot(ctx, region, id, SnapshotRef{ID: version}, edits...)
}

// ReadHistorySnapshot reads the snapshot for a catalog history row and checks it
// against the row's version ID and number. It fails when the row has no version
// ID.
func (c Reader) ReadHistorySnapshot(ctx context.Context, region, id string, row k0rdent.ClusterTypeVersion) (ClusterType, error) {
	if row.VersionId == nil {
		return ClusterType{}, k0rdent.NewRequestError("getClusterTypeVersion", errors.New("cluster type history entry has no version ID"))
	}
	return c.ReadVersionSnapshot(ctx, region, id, SnapshotRef{ID: *row.VersionId, Number: row.Version})
}

// ReadVersionSnapshot reads a version snapshot of a cluster type template with
// the given request editors applied. It fails when the reply identifies another
// cluster type, region, or version.
func (c Reader) ReadVersionSnapshot(ctx context.Context, region, id string, ref SnapshotRef, edits ...k0rdent.RequestEditorFn) (ClusterType, error) {
	scope := snapshotScope{region: region, id: id, version: &ref.ID, number: ref.Number}
	value, _, err := c.readTemplate(ctx, "getClusterTypeVersion", scope, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetClusterTypeVersion(ctx, region, id, ref.ID, edits...)
	})
	if err != nil {
		return ClusterType{}, err
	}
	return *value, nil
}

func (c Reader) readTemplate(ctx context.Context, operation string, scope snapshotScope, send func(context.Context) (*http.Response, error)) (*ClusterType, behavior.Response, error) {
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodGet, operation, send)
	if err != nil {
		return nil, answer, err
	}
	value, err := behavior.Decode[ClusterType](answer, operation, http.StatusOK)
	if err != nil {
		return nil, answer, err
	}
	if problem := scope.problem(value); problem != "" {
		failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
		failure.Message = problem
		return nil, behavior.Response{}, failure
	}
	return &value, answer, nil
}

const (
	wrongClusterType    = "response identifies a different cluster type or region"
	wrongClusterVersion = "response identifies a different cluster type version"
)

func (s snapshotScope) problem(value ClusterType) string {
	switch {
	case value.Id != nil && *value.Id != "" && *value.Id != s.id:
		return wrongClusterType
	case versionsConflict(s.version, value.VersionId):
		return wrongClusterVersion
	case s.number != nil && value.Version != nil && *value.Version != *s.number:
		return "response reports a different cluster type version number"
	case value.SelfLink == nil:
		return ""
	default:
		return s.linkProblem(*value.SelfLink, value.VersionId)
	}
}

func (s snapshotScope) linkProblem(selfLink string, reported *uuid.UUID) string {
	if link, known := clusterTypeVersionRoute.Params(selfLink); known {
		if s.scopeConflicts(link) {
			return wrongClusterType
		}
		version, err := uuid.Parse(link["versionId"])
		if err != nil || versionsConflict(s.version, &version) || versionsConflict(reported, &version) {
			return wrongClusterVersion
		}
		return ""
	}
	if link, known := clusterTypeRoute.Params(selfLink); known && s.scopeConflicts(link) {
		return wrongClusterType
	}
	return ""
}

func (s snapshotScope) scopeConflicts(link map[string]string) bool {
	return link["region"] != s.region || link["id"] != s.id
}

func versionsConflict(expected, observed *uuid.UUID) bool {
	return expected != nil && observed != nil && *expected != *observed
}
