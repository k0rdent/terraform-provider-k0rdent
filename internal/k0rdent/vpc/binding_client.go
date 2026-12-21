package vpc

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

// BindingClient runs the shared VPC binding operations against one wire client.
// Policy decides which failures are retried.
type BindingClient struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// ReadOptions makes a VPC read confirm something the caller already saw.
// ExpectedUID requires the reply to report the same identity and RequireGroups
// requires a complete securityGroups array.
type ReadOptions struct {
	ExpectedUID   *uuid.UUID
	RequireGroups bool
}

// GetVPC rejects a conflicting name or scope. A caller confirming a prior
// write can also require the same UID and an explicitly reported binding.
func (c BindingClient) GetVPC(ctx context.Context, region, project, id string, options ReadOptions, edits ...k0rdent.RequestEditorFn) (*k0rdent.VPC, behavior.Response, error) {
	const operation = "getVPC"
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetVPC(ctx, region, project, id, edits...)
	})
	if err != nil {
		if options.ExpectedUID != nil {
			// A refusal cannot confirm a prior observation, even if it is a 404.
			return nil, behavior.Response{}, err
		}
		return nil, answer, err
	}
	observed, err := behavior.Decode[k0rdent.VPC](answer, operation, http.StatusOK)
	if err == nil {
		err = checkVPCRead(observed, answer, region, project, id, options)
	}
	if err != nil {
		return nil, behavior.Response{}, err
	}
	observed.SecurityGroups = bindingGroups(observed.SecurityGroups)
	return &observed, answer, nil
}

// BindingWatch reads one VPC repeatedly and remembers its UID so later reads
// prove they still see the same VPC.
type BindingWatch struct {
	client BindingClient
	target vpcref.Reference
	uid    *uuid.UUID
}

// WatchBinding returns a watch for one VPC. A nil uid lets the first successful
// read establish the identity.
func (c BindingClient) WatchBinding(region, project, id string, uid *uuid.UUID) *BindingWatch {
	return &BindingWatch{client: c, target: vpcref.Reference{Region: region, Project: project, ID: id}, uid: copyUID(uid)}
}

// Read fetches the watched VPC once. With requireGroups a missing
// securityGroups array is an error, and the first successful read records the
// UID when the watch had none.
func (w *BindingWatch) Read(ctx context.Context, requireGroups bool) (*k0rdent.VPC, behavior.Response, error) {
	observed, answer, err := w.client.GetVPC(ctx, w.target.Region, w.target.Project, w.target.ID,
		ReadOptions{ExpectedUID: w.uid, RequireGroups: requireGroups})
	if observed != nil && w.uid == nil {
		w.uid = copyUID(observed.Uid)
	}
	return observed, answer, err
}

// UID returns a copy of the identity established by the receipt or a checked read.
func (w *BindingWatch) UID() *uuid.UUID { return copyUID(w.uid) }

// HasUID reports whether the watch has established the VPC's UID.
func (w *BindingWatch) HasUID() bool { return w.uid != nil }

func copyUID(uid *uuid.UUID) *uuid.UUID {
	if uid == nil {
		return nil
	}
	return new(*uid)
}

// Confirm requires one read with complete bindings and returns only its error.
// A nil result proves the VPC still exists with the watched UID and a readable
// binding.
func (w *BindingWatch) Confirm(ctx context.Context) error {
	_, _, err := w.Read(ctx, true)
	return err
}

// SetVPCSecurityGroups replaces the watched VPC's groups. When the write is
// accepted without conflict and the watch had no UID, the accepted UID is
// recorded for later reads.
func (w *BindingWatch) SetVPCSecurityGroups(ctx context.Context, groups []string, edits ...k0rdent.RequestEditorFn) (BindingWrite, behavior.Response, error) {
	write, answer, err := w.client.SetVPCSecurityGroups(ctx, w.target.Region, w.target.Project, w.target.ID, groups, w.UID(), edits...)
	if w.uid == nil && write.Accepted && write.ReceiptConflict == nil {
		w.uid = copyUID(write.UID)
	}
	return write, answer, err
}

// ListVPCs reads a scoped page and discards it if the collection or an entry
// is invalid. An omitted or null binding is an empty group list.
func (c BindingClient) ListVPCs(ctx context.Context, region, project string, params *k0rdent.ListVPCsParams, requireCollection bool, edits ...k0rdent.RequestEditorFn) (k0rdent.VPCPage, error) {
	const operation = "listVPCs"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListVPCs(ctx, region, project, params, edits...)
	})
	if err != nil {
		return k0rdent.VPCPage{}, err
	}
	page, err := behavior.Decode[k0rdent.VPCPage](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.VPCPage{}, err
	}
	if problem := vpcPageProblem(page, params, requireCollection); problem != "" {
		return k0rdent.VPCPage{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, problem)
	}
	for i := range page.Vpcs {
		observed := &page.Vpcs[i]
		if err := checkVPCIdentity(*observed, answer, operation, region, project, observed.Id); err != nil {
			return k0rdent.VPCPage{}, err
		}
		observed.SecurityGroups = bindingGroups(observed.SecurityGroups)
	}
	return page, nil
}

// CatalogLimits bounds a catalog walk. Attempts is the number of times a walk
// may restart when the server's total keeps moving.
type CatalogLimits struct {
	PageSize, MaxPages, Attempts int
}

// CatalogReader reads one offset addressed page of VPCs. Its methods walk a
// whole catalog under CatalogLimits.
type CatalogReader func(context.Context, *k0rdent.ListVPCsParams) (k0rdent.VPCPage, error)

// Catalog returns a reader bound to a region and project. With requireCollection
// every page must carry a VPC array.
func (c BindingClient) Catalog(region, project string, requireCollection bool, edits ...k0rdent.RequestEditorFn) CatalogReader {
	return func(ctx context.Context, params *k0rdent.ListVPCsParams) (k0rdent.VPCPage, error) {
		return c.ListVPCs(ctx, region, project, params, requireCollection, edits...)
	}
}

// Items yields catalog rows one at a time, starting from the paging fields in
// params. The first page error ends the sequence with that error.
func (read CatalogReader) Items(ctx context.Context, params *k0rdent.ListVPCsParams) iter.Seq2[k0rdent.VPC, error] {
	var query k0rdent.ListVPCsParams
	if params != nil {
		query = *params
	}
	paging := behavior.Paging{Offset: query.Offset, Limit: query.Limit, PageToken: query.PageToken, PageSize: query.PageSize}
	return behavior.PageItems(ctx, paging, func(ctx context.Context, position behavior.Paging) (behavior.Page[k0rdent.VPC], error) {
		next := query
		next.Offset, next.PageToken = position.Offset, position.PageToken
		page, err := read(ctx, &next)
		return behavior.Page[k0rdent.VPC]{
			Items: page.Vpcs, Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount, NextToken: page.NextPageToken,
		}, err
	})
}

// All returns every VPC in the catalog under the given limits. The bool reports
// whether the walk reached the server's total without that total moving.
func (read CatalogReader) All(ctx context.Context, limits CatalogLimits) ([]k0rdent.VPC, bool, error) {
	return read.collect(ctx, k0rdent.ListVPCsParams{}, limits)
}

// BindingEntry is a VPC offered as a binding target, with the display name the
// server reported when there is one.
type BindingEntry struct {
	VPC         string
	DisplayName *string
}

// BindingEntries omits unnamed VPCs and VPCs that are being removed.
func (read CatalogReader) BindingEntries(ctx context.Context, limits CatalogLimits) ([]BindingEntry, bool, error) {
	rows, stable, err := read.All(ctx, limits)
	if err != nil {
		return nil, stable, err
	}
	var entries []BindingEntry
	for _, row := range rows {
		state, _ := bindingLifecycleState(row.State)
		if row.Id == "" || BindingPhaseOf(state) == BindingDeleting || state == "deleted" {
			continue
		}
		entries = append(entries, BindingEntry{VPC: row.Id, DisplayName: row.DisplayName})
	}
	return entries, stable, nil
}

// BindingIDs returns the IDs of the VPCs that BindingEntries would offer, in the
// catalog order. The stable flag is passed through from the walk.
func (read CatalogReader) BindingIDs(ctx context.Context, limits CatalogLimits) ([]string, bool, error) {
	entries, stable, err := read.BindingEntries(ctx, limits)
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry.VPC)
	}
	return ids, stable, err
}

// FirstOwnedVPC returns the lowest VPC ID owned by a cluster or an instance
// group. It returns a request error for any other owner kind, and nil when the
// owner has no VPC.
func (read CatalogReader) FirstOwnedVPC(ctx context.Context, kind k0rdent.VPCOwnerKind, owner string, limits CatalogLimits) (*string, bool, error) {
	var params k0rdent.ListVPCsParams
	switch kind {
	case k0rdent.VPCOwnerKindCluster:
		params.ClusterId = &owner
	case k0rdent.VPCOwnerKindInstanceGroup:
		params.InstanceGroupId = &owner
	default:
		return nil, false, k0rdent.NewRequestError("listVPCs", errors.New("unsupported VPC owner kind"))
	}
	rows, stable, err := read.collect(ctx, params, limits)
	if err != nil || len(rows) == 0 {
		return nil, stable, err
	}
	first := slices.MinFunc(rows, func(a, b k0rdent.VPC) int { return cmp.Compare(a.Id, b.Id) })
	return &first.Id, stable, nil
}

func (read CatalogReader) collect(ctx context.Context, params k0rdent.ListVPCsParams, limits CatalogLimits) ([]k0rdent.VPC, bool, error) {
	return behavior.ReadStableOffsetPages(limits.PageSize, limits.MaxPages, limits.Attempts,
		func(v k0rdent.VPC) string { return v.Id },
		func(offset, limit int32) (behavior.OffsetPage[k0rdent.VPC], error) {
			params.Offset, params.Limit = &offset, &limit
			page, err := read(ctx, &params)
			return behavior.OffsetPage[k0rdent.VPC]{Items: page.Vpcs, Total: page.TotalCount}, err
		})
}

func vpcPageProblem(page k0rdent.VPCPage, params *k0rdent.ListVPCsParams, requireCollection bool) string {
	if params == nil {
		params = &k0rdent.ListVPCsParams{}
	}
	request := behavior.Paging{Offset: params.Offset, Limit: params.Limit, PageToken: params.PageToken, PageSize: params.PageSize}
	paging := behavior.Page[k0rdent.VPC]{Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount, NextToken: page.NextPageToken}
	if problem := paging.PagingProblem(request, params.IncludeTotal); problem != "" {
		return problem
	}
	if page.Vpcs == nil && (requireCollection || paging.RequiresCollection(request)) {
		return "response is missing required array vpcs"
	}
	return ""
}

func checkVPCRead(observed k0rdent.VPC, answer behavior.Response, region, project, id string, options ReadOptions) error {
	const operation = "getVPC"
	if err := checkVPCIdentity(observed, answer, operation, region, project, id); err != nil {
		return err
	}
	if options.RequireGroups {
		if err := requireBindingGroups(observed.SecurityGroups, answer, operation); err != nil {
			return err
		}
	}
	return checkBindingUID(options.ExpectedUID, observed.Uid, answer, operation)
}

func checkVPCIdentity(observed k0rdent.VPC, answer behavior.Response, operation, region, project, id string) error {
	if conflictingField(observed.Region, region) || conflictingField(observed.ProjectId, project) {
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response identifies a VPC in another region or project")
	}
	if observed.SelfLink != nil {
		if link, recognized := vpcref.ParseReference(*observed.SelfLink); recognized {
			if link.Region != region || link.Project != project {
				return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response identifies a VPC in another region or project")
			}
			if id != "" && link.ID != id {
				return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response identifies a different VPC")
			}
		}
	}
	if id != "" && observed.Id != "" && observed.Id != id {
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response identifies a different VPC")
	}
	return nil
}

func conflictingField(value *string, expected string) bool {
	return value != nil && *value != "" && *value != expected
}

// BindingWrite can report acceptance even when the receipt can't be decoded.
type BindingWrite struct {
	Receipt  k0rdent.VPC
	Accepted bool
	// UID is the identity known before the write or confirmed by its accepted reply.
	// It is retained even when the binding itself cannot be read.
	UID *uuid.UUID
	// ReceiptUID is the UID actually present in the decoded receipt.
	ReceiptUID *uuid.UUID
	// ReceiptConflict means the accepted reply contradicts the requested VPC or binding.
	ReceiptConflict error
	omittedGroups   bool
}

// SetVPCSecurityGroups sends one binding replacement in the supplied order.
// An empty list requests the platform's default group.
// When supplied, expectedUID must agree with any UID the receipt reports.
func (c BindingClient) SetVPCSecurityGroups(ctx context.Context, region, project, id string, groups []string, expectedUID *uuid.UUID, edits ...k0rdent.RequestEditorFn) (BindingWrite, behavior.Response, error) {
	const operation = "setVPCSecurityGroups"
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodPost, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.SetVPCSecurityGroups(ctx, region, project, id, BindingRequest(groups), edits...)
	})
	result := BindingWrite{Accepted: bindingAccepted(answer, err, operation)}
	if result.Accepted {
		result.UID = expectedUID
	}
	if err != nil {
		return result, answer, err
	}
	observed, err := behavior.Decode[k0rdent.VPC](answer, operation, http.StatusAccepted)
	if err != nil {
		return result, answer, err
	}
	if err := checkVPCIdentity(observed, answer, operation, region, project, id); err != nil {
		result.ReceiptConflict = err
		return result, answer, err
	}
	result.ReceiptUID = observed.Uid
	if observed.Uid == nil {
		observed.Uid = expectedUID
	} else if err := checkBindingUID(expectedUID, observed.Uid, answer, operation); err != nil {
		result.ReceiptConflict = err
		return result, answer, err
	}
	result.UID = observed.Uid
	if len(groups) > 0 {
		if err := requireBindingGroups(observed.SecurityGroups, answer, operation); err != nil {
			return result, answer, err
		}
		if !slices.Equal(observed.SecurityGroups, groups) {
			result.ReceiptConflict = k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response did not echo the requested security groups in order")
			return result, answer, result.ReceiptConflict
		}
	}
	result.omittedGroups = observed.SecurityGroups == nil
	observed.SecurityGroups = bindingGroups(observed.SecurityGroups)
	result.Receipt = observed
	return result, answer, nil
}

func bindingAccepted(answer behavior.Response, err error, operation string) bool {
	if answer.HTTP != nil {
		return answer.HTTP.StatusCode == http.StatusAccepted
	}
	// A failed body read can leave the successful HTTP status in the error.
	var failure *k0rdent.APIError
	return errors.As(err, &failure) && failure.Operation == operation && failure.StatusCode == http.StatusAccepted
}

// Operations runs the shared VPC reads and binding writes. The embedded
// BindingClient carries the wire client and retry policy.
type Operations struct {
	BindingClient
}

// Reader returns a function that reads the watched VPC once as a binding
// observation, shaped for a polling helper. A failed read gives a nil
// observation with the error.
func (w *BindingWatch) Reader(requireGroups bool) func(context.Context) (*BindingObservation, behavior.Response, error) {
	return func(ctx context.Context) (*BindingObservation, behavior.Response, error) {
		return bindingResult(w.Read(ctx, requireGroups))
	}
}

// SnapshotReader keeps the checked binding even if the default group lookup fails.
func (w *BindingWatch) SnapshotReader(mode BindingMode) func(context.Context) (*BindingSnapshot, behavior.Response, error) {
	read := w.Reader(false)
	return func(ctx context.Context) (*BindingSnapshot, behavior.Response, error) {
		observed, answer, err := read(ctx)
		if observed == nil || err != nil {
			return nil, answer, err
		}
		return new(w.DescribeBinding(ctx, *observed, mode)), answer, nil
	}
}

// LifecycleReader reads a VPC's state for lifecycle polling. It reports the
// state string and whether the reply carried one.
type LifecycleReader func(context.Context) (state string, reported bool, answer behavior.Response, err error)

// LifecycleReader returns a function that polls the watched VPC's state,
// optionally requiring complete bindings.
func (w *BindingWatch) LifecycleReader(requireGroups bool) LifecycleReader {
	return func(ctx context.Context) (string, bool, behavior.Response, error) {
		return lifecycleResult(w.Read(ctx, requireGroups))
	}
}

// LifecycleReader returns a function that polls the state of any VPC in a
// region and project without expecting a UID.
func (c BindingClient) LifecycleReader(region, project, id string) LifecycleReader {
	return func(ctx context.Context) (string, bool, behavior.Response, error) {
		return lifecycleResult(c.GetVPC(ctx, region, project, id, ReadOptions{}))
	}
}

func lifecycleResult(observed *k0rdent.VPC, answer behavior.Response, err error) (string, bool, behavior.Response, error) {
	if err != nil || observed == nil {
		return "", false, answer, err
	}
	state, reported := bindingLifecycleState(observed.State)
	return state, reported, answer, nil
}

func bindingResult(observed *k0rdent.VPC, answer behavior.Response, err error) (*BindingObservation, behavior.Response, error) {
	if err != nil || observed == nil {
		return nil, answer, err
	}
	return new(ObserveBinding(*observed)), answer, nil
}

// Groups returns the group list reported by the accepted receipt. An
// unconfirmed list stays nil so an earlier binding cannot claim ownership.
func (w BindingWrite) Groups() []string {
	if w.omittedGroups {
		return nil
	}
	return w.Receipt.SecurityGroups
}
