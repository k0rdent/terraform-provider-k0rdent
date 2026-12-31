package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwaremint"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const hardwareNodeFloor = 2
const hardwareNodeBudget = "REAL_API_NODE_BUDGET"
const hardwareRequestTimeout = 15 * time.Second

var (
	errHardwareCapacityInsufficient = errors.New("insufficient hardware capacity")
	errHardwareStorageUnavailable   = errors.New("no active storage share type")
	hardwareQuotaID                 = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
)

type hardwareCapacity struct {
	QuotaHeadroom *int64 // what the quota has left now
	QuotaScope    string // whose quota leaves the least, the project's or the organization's
	Budget        int64  // the lowest limit, which is never above the run's cap
	Pools         []hardwarePoolCapacity
	reserved      bool
}

type hardwarePoolCapacity = poolcapacity.Pool

func checkHardwareCapacity(ctx context.Context, e env) (hardwareCapacity, error) {
	d := hardwareReleaseDriver{do: e}
	return d.readCapacity(ctx)
}

func (d *hardwareReleaseDriver) client() (*k0rdent.ClientWithResponses, error) {
	if d.api == nil {
		api, err := hardwareCapacityAPI(d.do)
		if err != nil {
			return nil, err
		}
		d.api = api
	}
	return d.api, nil
}

func (d *hardwareReleaseDriver) readCapacity(ctx context.Context) (hardwareCapacity, error) {
	e := d.do
	var capacity hardwareCapacity
	if _, _, err := hardwareQuotaScope(e); err != nil {
		return capacity, settingsError{err}
	}
	if e[poolcapacity.SourceSetting] != "" {
		return d.readReservedCapacity(ctx)
	}
	pools, err := poolcapacity.ParsePools(e["K0RDENT_REGION"], e["REAL_API_CAPACITY_POOLS"])
	if err != nil {
		return capacity, settingsError{err}
	}
	if _, err = hardwareBudgetCap(e[hardwareNodeBudget]); err != nil {
		return capacity, settingsError{err}
	}
	prom, err := poolcapacity.New(e["REAL_API_PROMETHEUS_URL"], e["REAL_API_PROMETHEUS_TOKEN"])
	if err != nil {
		return capacity, settingsError{err}
	}
	quota, err := d.readQuota(ctx)
	if err != nil {
		return capacity, err
	}
	capacity.QuotaHeadroom, capacity.Budget, capacity.QuotaScope = quota.Headroom, *quota.Limit, quota.Where()

	var shortages []error
	if capacity.Budget < hardwareNodeFloor {
		shortages = append(shortages, fmt.Errorf("%w: %d-node release budget, need at least %d",
			errHardwareCapacityInsufficient, capacity.Budget, hardwareNodeFloor))
	}
	for _, pool := range pools {
		pool.Free, err = prom.Free(ctx, pool, time.Now().Unix())
		if err != nil {
			return capacity, fmt.Errorf("free capacity in %s/%s/%s: %w", pool.Provider, pool.Region, pool.MachineType, err)
		}
		capacity.Pools = append(capacity.Pools, pool)
		if pool.Free < pool.Required {
			shortages = append(shortages, fmt.Errorf("%w: %s/%s/%s has %d free, need %d",
				errHardwareCapacityInsufficient, pool.Provider, pool.Region, pool.MachineType, pool.Free, pool.Required))
		}
	}
	return capacity, errors.Join(shortages...)
}

func (d *hardwareReleaseDriver) readReservedCapacity(ctx context.Context) (hardwareCapacity, error) {
	pool, total, err := poolcapacity.ReadReservation(ctx, func(key string) string { return d.do[key] }, d.do.List())
	if err != nil {
		if !errors.Is(err, poolcapacity.ErrReservationUnread) {
			err = settingsError{err}
		}
		return hardwareCapacity{}, err
	}
	capacity := hardwareCapacity{Budget: total, Pools: []hardwarePoolCapacity{pool}, reserved: true}
	if total < hardwareNodeFloor || pool.Free < pool.Required {
		return capacity, fmt.Errorf("%w: reservation has %d total and %d free, need at least %d total and %d free",
			errHardwareCapacityInsufficient, total, pool.Free, hardwareNodeFloor, pool.Required)
	}
	return capacity, nil
}

func hardwareQuotaScope(e env) (org, project string, err error) {
	org, project = e["REAL_API_ORGANIZATION_ID"], e["K0RDENT_PROJECT"]
	if !hardwareQuotaID.MatchString(org) || !hardwareQuotaID.MatchString(project) {
		return "", "", errors.New("REAL_API_ORGANIZATION_ID and K0RDENT_PROJECT must be organization and project IDs")
	}
	if e["K0RDENT_CLIENT_ID"] == "" || e["K0RDENT_CLIENT_SECRET"] == "" {
		return "", "", errors.New("hardware quota requires the k0rdent service account credentials")
	}
	return org, project, nil
}

func hardwareCapacityAPI(e env) (*k0rdent.ClientWithResponses, error) {
	options := []k0rdent.Option{
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(e["K0RDENT_CLIENT_ID"], e["K0RDENT_CLIENT_SECRET"], nil)),
		k0rdent.WithTimeout(hardwareRequestTimeout),
	}
	if e[hardwaremint.FileEnv] != "" && e[hardwaremint.HostEnv] != "" {
		base := k0rdent.NewPlatformTransport(nil)
		paced := k0rdent.PaceHardwareMints(base, func(key string) string { return e[key] })
		options = append(options, k0rdent.WithTransport(paced))
	}
	return k0rdent.New(e["K0RDENT_ENDPOINT"], options...)
}

// hardwareCatalogRead uses the safe read retry policy. A sign-in refusal
// arrives before a catalog response, so handle its Retry-After separately.
func hardwareCatalogRead[T any](ctx context.Context, operation string, send func(context.Context) (*http.Response, error)) (_ T, failure error) {
	defer func() {
		if failure != nil {
			failure = catalogReadError{failure}
		}
	}()
	policy := behavior.DefaultRetryPolicy()
	for attempt := 0; ; attempt++ {
		result, err := behavior.Call[T](ctx, policy, http.MethodGet, operation, send, http.StatusOK)
		answer, ok := errors.AsType[*k0rdent.APIError](err)
		if attempt >= policy.Retries || !ok || !errors.Is(err, k0rdent.ErrTokenMint) || answer.StatusCode != http.StatusTooManyRequests {
			return result, err
		}
		after, ok := behavior.ParseRetryAfter(answer.Header.Get("Retry-After"), time.Now())
		if !ok {
			after = time.Second
		}
		if after > policy.MaxRetryAfter {
			return result, err
		}
		if stopped := pause(ctx, after); stopped != nil {
			return result, errors.Join(err, stopped)
		}
	}
}

type catalogReadError struct{ error }

func (e catalogReadError) Error() string { return k0rdent.RedactDiagnosticText(e.error.Error()) }
func (e catalogReadError) Unwrap() error { return e.error }

// The shared cluster must be able to request an older available version.
func (d *hardwareReleaseDriver) requireOlderVersion(ctx context.Context) error {
	api, err := d.client()
	if err != nil {
		return err
	}
	id := d.do["ACC_REAL_CLUSTER_TYPE"]
	params := k0rdent.ListClusterTypeVersionsParams{
		Status: new(k0rdent.ClusterTypeVersionStatusAvailable),
		Offset: new(k0rdent.Offset), Limit: new(k0rdent.Limit(100)), IncludeTotal: new(true),
	}
	available := 0
	for {
		page, err := hardwareCatalogRead[k0rdent.ClusterTypeVersionPage](ctx, "listClusterTypeVersions", func(ctx context.Context) (*http.Response, error) {
			return api.ListClusterTypeVersions(ctx, d.do["K0RDENT_REGION"], id, &params)
		})
		if err != nil {
			return fmt.Errorf("could not list the versions of cluster type %s: %w", id, err)
		}
		available += countAvailableVersions(page.Versions)
		more, err := advanceVersionPage(id, &page, params.Offset)
		if err != nil {
			return err
		}
		if !more {
			break
		}
	}
	if available < 2 {
		return fmt.Errorf("cluster type %s has %d available versions, pipeline-shared needs two", id, available)
	}
	return nil
}

func advanceVersionPage(id string, page *k0rdent.ClusterTypeVersionPage, offset *int32) (more bool, err error) {
	next := int64(*offset) + int64(len(page.Versions))
	if page.Offset != nil && *page.Offset != *offset {
		return false, fmt.Errorf("unexpected version page for cluster type %s", id)
	}
	if page.TotalCount == nil || next >= *page.TotalCount {
		return false, nil
	}
	if len(page.Versions) == 0 || !setPageOffset(offset, next) {
		return false, fmt.Errorf("incomplete version list for cluster type %s", id)
	}
	return true, nil
}

func countAvailableVersions(versions []k0rdent.ClusterTypeVersion) int {
	available := 0
	for _, version := range versions {
		if version.Status == k0rdent.ClusterTypeVersionStatusAvailable {
			available++
		}
	}
	return available
}

func setPageOffset(offset *int32, next int64) bool {
	if next < 0 || next > math.MaxInt32 {
		return false
	}
	*offset = int32(next)
	return true
}

func checkHardwareStorage(ctx context.Context, e env) error {
	return (&hardwareReleaseDriver{do: e}).checkStorage(ctx)
}
func (d *hardwareReleaseDriver) checkStorage(ctx context.Context) error {
	e := d.do
	api, err := d.client()
	if err != nil {
		return errors.New("the hardware storage check needs a valid API endpoint")
	}
	params := k0rdent.ListShareTypesParams{Limit: new(k0rdent.Limit(500)), Offset: new(k0rdent.Offset), IncludeTotal: new(true)}
	var total int64
	complete := true
	for {
		page, err := hardwareCatalogRead[k0rdent.ShareTypePage](ctx, "listShareTypes", func(ctx context.Context) (*http.Response, error) {
			return api.ListShareTypes(ctx, e["K0RDENT_REGION"], &params)
		})
		if err != nil {
			return fmt.Errorf("could not read the hardware storage catalog: %w", err)
		}
		if done, err := checkHardwareStoragePage(&page, *params.Offset, total); done {
			return err
		}
		total = *page.TotalCount
		offset, limit := int64(*params.Offset), int64(*params.Limit)
		complete = complete && int64(len(*page.ShareTypes)) == min(limit, total-offset)
		next := offset + limit
		switch {
		case next >= total && complete:
			return errHardwareStorageUnavailable
		case next >= total || next > math.MaxInt32:
			return nil
		}
		*params.Offset += *params.Limit
	}
}

func checkHardwareStoragePage(page *k0rdent.ShareTypePage, offset int32, total int64) (done bool, err error) {
	if offset == 0 && realapi.EmptyShareTypeCatalog(*page) {
		return true, fmt.Errorf("storage not proven because the region reports zero share types: %w", errHardwareStorageUnavailable)
	}
	if !validHardwareStoragePage(page, offset, total) {
		return true, nil
	}
	return slices.ContainsFunc(*page.ShareTypes, activeHardwareShareType), nil
}

func validHardwareStoragePage(page *k0rdent.ShareTypePage, offset int32, total int64) bool {
	return page.ShareTypes != nil && page.TotalCount != nil && *page.TotalCount != 0 &&
		(offset == 0 || *page.TotalCount == total)
}

func activeHardwareShareType(share k0rdent.ShareType) bool {
	return share.State == nil || *share.State == k0rdent.ShareTypeStateActive
}

// The walkthrough uses the first cluster worker pool and any with a positive minimum.
// The group needs a host in its first pool and uses catalog defaults for the rest.
func hardwareWalkthroughNodes(pools []k0rdent.ClusterTypeNodePool) (int64, error) {
	own, hosts, err := hardwareWalkthroughParts(pools, nil, nil)
	return own + hosts, err
}

// hardwareWalkthroughParts are the servers of the walkthrough's cluster and of
// its instance group.
func hardwareWalkthroughParts(pools []k0rdent.ClusterTypeNodePool, machines, growth machineCounts) (own, hosts int64, err error) {
	firstWorker := true
	for _, pool := range pools {
		minimum := *cmp.Or(pool.NodeCountMin, new(int32))
		defaultNodes := *cmp.Or(pool.NodeCountDefault, new(int32))
		cluster, group := defaultNodes, defaultNodes
		switch {
		case pool.Role == k0rdent.NodePoolRoleWorker && firstWorker:
			cluster, group = minimum, max(minimum, 1)
			firstWorker = false
		case pool.NodeCountDefault == nil:
			return 0, 0, fmt.Errorf("the hardware walkthrough needs a default size for pool %s", pool.Id)
		case pool.Role == k0rdent.NodePoolRoleWorker && minimum > 0:
			cluster = minimum
		}
		machines.add(pool, int64(cluster))
		growth.add(pool, int64(group))
		own, hosts = own+int64(cluster), hosts+int64(group)
	}
	if firstWorker {
		return 0, 0, errors.New("the hardware walkthrough cluster type needs a worker pool")
	}
	return own, hosts, nil
}
