package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/quota"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const hardwareNodeFloor = 2
const hardwareNodeBudget = "REAL_API_NODE_BUDGET"
const hardwareRequestTimeout = 15 * time.Second

// The pinned infrastructure service uses the OTel default of one minute.
const hardwareMaxCapacityAge = 2 * time.Minute

var (
	errHardwareCapacityInsufficient = errors.New("insufficient hardware capacity")
	errHardwareStorageUnavailable   = errors.New("no active storage share type")
	hardwareQuotaID                 = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	hardwarePoolLabel               = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

type hardwareCapacity struct {
	QuotaHeadroom *int64
	Budget        int64
	Pools         []hardwarePoolCapacity
}

type hardwarePoolCapacity struct {
	Provider    string
	Region      string
	MachineType string
	Required    int64
	Free        int64
}

func checkHardwareCapacity(ctx context.Context, e env) (hardwareCapacity, error) {
	var capacity hardwareCapacity
	org, project, err := hardwareQuotaScope(e)
	if err != nil {
		return capacity, err
	}
	pools, err := hardwarePools(e["K0RDENT_REGION"], e["REAL_API_CAPACITY_POOLS"])
	if err != nil {
		return capacity, err
	}
	rawBudget := e[hardwareNodeBudget]
	ceiling, err := hardwareBudgetCap(rawBudget)
	if err != nil {
		return capacity, err
	}
	prom, err := newHardwarePrometheus(e)
	if err != nil {
		return capacity, err
	}
	api, err := hardwareCapacityAPI(e)
	if err != nil {
		return capacity, errors.New("hardware quota requires a valid K0RDENT_ENDPOINT")
	}
	capacity.QuotaHeadroom, err = hardwareQuotaHeadroom(ctx, api, org, project)
	if err != nil {
		return capacity, err
	}
	switch {
	case capacity.QuotaHeadroom != nil:
		capacity.Budget = min(*capacity.QuotaHeadroom, ceiling)
	case rawBudget == "":
		return capacity, fmt.Errorf("set %s to the node count the project owner agreed to", hardwareNodeBudget)
	default:
		capacity.Budget = ceiling
	}

	var shortages []error
	if capacity.Budget < hardwareNodeFloor {
		shortages = append(shortages, fmt.Errorf("%w: %d-node release budget, need at least %d",
			errHardwareCapacityInsufficient, capacity.Budget, hardwareNodeFloor))
	}
	for _, pool := range pools {
		pool.Free, err = prom.free(ctx, pool, time.Now().Unix())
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
	return k0rdent.New(e["K0RDENT_ENDPOINT"],
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(e["K0RDENT_CLIENT_ID"], e["K0RDENT_CLIENT_SECRET"], nil)),
		k0rdent.WithTimeout(hardwareRequestTimeout))
}

func checkHardwareStorage(ctx context.Context, e env) error {
	api, err := hardwareCapacityAPI(e)
	if err != nil {
		return errors.New("the hardware storage check needs a valid API endpoint")
	}
	params := k0rdent.ListShareTypesParams{Limit: new(k0rdent.Limit(500)), Offset: new(k0rdent.Offset), IncludeTotal: new(true)}
	var total int64
	complete := true
	for {
		result, err := api.ListShareTypesWithResponse(ctx, e["K0RDENT_REGION"], &params)
		if err != nil || result.JSON200 == nil {
			return errors.New("could not read the hardware storage catalog")
		}
		page := result.JSON200
		if *params.Offset == 0 && realapi.EmptyShareTypeCatalog(*page) {
			return fmt.Errorf("%w: the region reports zero share types", errHardwareStorageUnavailable)
		}
		if !validHardwareStoragePage(page, *params.Offset, total) {
			return nil
		}
		total = *page.TotalCount
		if slices.ContainsFunc(*page.ShareTypes, activeHardwareShareType) {
			return nil
		}
		offset, limit := int64(*params.Offset), int64(*params.Limit)
		complete = complete && int64(len(*page.ShareTypes)) == min(limit, total-offset)
		next := offset + limit
		if next >= total {
			if complete {
				return errHardwareStorageUnavailable
			}
			return nil
		}
		if next > math.MaxInt32 {
			return nil
		}
		*params.Offset += *params.Limit
	}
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
	var total int64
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
			return 0, fmt.Errorf("the hardware walkthrough needs a default size for pool %s", pool.Id)
		case pool.Role == k0rdent.NodePoolRoleWorker && minimum > 0:
			cluster = minimum
		}
		total += int64(cluster) + int64(group)
	}
	if firstWorker {
		return 0, errors.New("the hardware walkthrough cluster type needs a worker pool")
	}
	return total, nil
}

func hardwarePools(region, spec string) ([]hardwarePoolCapacity, error) {
	if !hardwarePoolLabel.MatchString(region) {
		return nil, errors.New("K0RDENT_REGION must name the region being tested")
	}

	var pools []hardwarePoolCapacity
	seen := make(map[string]bool)
	for _, entry := range strings.Fields(spec) {
		key, count, _ := strings.Cut(entry, "=")
		provider, machineType, _ := strings.Cut(key, "/")
		n, err := strconv.ParseInt(count, 10, 32)
		if err != nil || n < 1 ||
			!hardwarePoolLabel.MatchString(provider) || !hardwarePoolLabel.MatchString(machineType) {
			return nil, errors.New("REAL_API_CAPACITY_POOLS entries must use provider/machine_type=node_count")
		}
		if seen[key] {
			return nil, errors.New("REAL_API_CAPACITY_POOLS contains a duplicate pool")
		}
		seen[key] = true
		pools = append(pools, hardwarePoolCapacity{Provider: provider, Region: region, MachineType: machineType, Required: n})
	}
	if len(pools) == 0 {
		return nil, errors.New("set REAL_API_CAPACITY_POOLS to at least one hardware capacity pool")
	}
	return pools, nil
}

func hardwarePrometheusEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		strings.HasSuffix(u.Path, "/api/v1/query") {
		host := u.Hostname()
		local := host == loopbackHostname || net.ParseIP(host).IsLoopback()
		if u.Scheme == httpsScheme || (u.Scheme == "http" && local) {
			return u, nil
		}
	}
	return nil, errors.New("REAL_API_PROMETHEUS_URL must be the scoped Prometheus /api/v1/query URL over HTTPS")
}

func hardwareQuotaHeadroom(ctx context.Context, api *k0rdent.ClientWithResponses, org, project string) (*int64, error) {
	reader := quota.Catalog{Wire: api.ClientInterface}
	view, err := reader.GetProjectQuota(ctx, org, project)
	if err != nil {
		return nil, hardwareQuotaReadError(ctx, err)
	}

	for _, dimension := range view.Dimensions {
		if dimension.Dimension != "node_count" {
			continue
		}
		if (dimension.Enforced && dimension.Headroom == nil) ||
			(dimension.OverLimit && dimension.Headroom != nil && *dimension.Headroom != 0) {
			return nil, errors.New("project quota has no unambiguous measured node_count headroom")
		}
		if dimension.Enforced {
			return dimension.Headroom, nil
		}
	}
	return nil, nil
}

func hardwareQuotaReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	switch {
	case !ok || failure.StatusCode == 0 || errors.Is(err, k0rdent.ErrTokenMint):
		return errors.New("read project quota failed")
	case failure.StatusCode != http.StatusOK:
		return fmt.Errorf("read project quota: HTTP %d", failure.StatusCode)
	case failure.Message != "":
		// The SDK discards HTTP 200 error bodies and supplies its own validation message.
		return fmt.Errorf("invalid project quota response: %s", failure.Message)
	default:
		return errors.New("project quota response is not a JSON quota view")
	}
}

type hardwarePrometheus struct {
	endpoint *url.URL
	token    string
}

func newHardwarePrometheus(e env) (hardwarePrometheus, error) {
	endpoint, err := hardwarePrometheusEndpoint(e["REAL_API_PROMETHEUS_URL"])
	if err != nil {
		return hardwarePrometheus{}, err
	}
	token := e["REAL_API_PROMETHEUS_TOKEN"]
	if strings.ContainsAny(token, "\r\n\x00") {
		return hardwarePrometheus{}, errors.New("REAL_API_PROMETHEUS_TOKEN is not a valid bearer header value")
	}
	return hardwarePrometheus{endpoint: endpoint, token: token}, nil
}

func (p hardwarePrometheus) free(ctx context.Context, pool hardwarePoolCapacity, now int64) (int64, error) {
	selector := fmt.Sprintf(`bmaas_pool_servers{kind="free",provider=%q,region=%q,machine_type=%q}`,
		pool.Provider, pool.Region, pool.MachineType)
	counts, err := p.query(ctx, pool, selector, now)
	if err != nil {
		return 0, err
	}
	// timestamp() returns sample times and respects the same stale markers as the count.
	sources, err := p.query(ctx, pool, "timestamp("+selector+")", now)
	if err != nil {
		return 0, err
	}
	if len(counts) != len(sources) {
		return 0, errors.New("free capacity and source timestamp queries disagree on series")
	}

	free := int64(-1)
	for key, count := range counts {
		source, ok := sources[key]
		if !ok {
			return 0, errors.New("free capacity series is missing its source timestamp")
		}
		if source <= float64(now)-hardwareMaxCapacityAge.Seconds() || source > float64(now) {
			return 0, errors.New("free capacity has a stale or future source timestamp")
		}
		if count < 0 || count > math.MaxInt32 || math.Trunc(count) != count {
			return 0, errors.New("free capacity is not a nonnegative node count")
		}
		if free >= 0 && free != int64(count) {
			return 0, errors.New("free capacity disagrees between matching series")
		}
		free = int64(count)
	}
	return free, nil
}

type hardwarePrometheusResponse struct {
	Status   string
	Warnings []string
	Data     struct {
		ResultType string
		Result     []struct {
			Metric map[string]string
			Value  []json.RawMessage
		}
	}
}

func (p hardwarePrometheus) query(ctx context.Context, pool hardwarePoolCapacity, query string, now int64) (map[string]float64, error) {
	endpoint := *p.endpoint
	endpoint.RawQuery = url.Values{"query": {query}, "time": {strconv.FormatInt(now, 10)}}.Encode()
	body, err := p.readQuery(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	var response hardwarePrometheusResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, errors.New("decode Prometheus free capacity failed")
	}
	if response.Status != "success" || response.Data.ResultType != "vector" || len(response.Warnings) != 0 {
		return nil, errors.New("expected a complete free capacity vector from Prometheus")
	}
	if len(response.Data.Result) == 0 {
		return nil, errors.New("no free capacity series for the requested pool")
	}

	samples := make(map[string]float64, len(response.Data.Result))
	for _, row := range response.Data.Result {
		if row.Metric["kind"] != "free" || row.Metric["provider"] != pool.Provider ||
			row.Metric["region"] != pool.Region || row.Metric["machine_type"] != pool.MachineType {
			return nil, errors.New("a series is outside the requested free capacity pool")
		}
		value, err := hardwarePrometheusSample(row.Value, now)
		if err != nil {
			return nil, err
		}
		delete(row.Metric, "__name__")
		key, err := json.Marshal(row.Metric)
		if err != nil {
			return nil, errors.New("encode Prometheus series labels failed")
		}
		if _, ok := samples[string(key)]; ok {
			return nil, errors.New("duplicate series in the Prometheus response")
		}
		samples[string(key)] = value
	}
	return samples, nil
}

func (p hardwarePrometheus) readQuery(ctx context.Context, endpoint url.URL) ([]byte, error) {
	queryCtx, cancel := context.WithTimeout(ctx, hardwareRequestTimeout)
	defer cancel()

	// This external endpoint uses its own credential and must never follow redirects.
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true, ForceAttemptHTTP2: true}
	client := retryablehttp.NewClient()
	client.Logger = nil
	client.RetryMax = 0
	client.CheckRetry = func(context.Context, *http.Response, error) (bool, error) { return false, nil }
	client.ErrorHandler = retryablehttp.PassthroughErrorHandler
	client.HTTPClient = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := retryablehttp.NewRequestWithContext(queryCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("build the Prometheus query failed")
	}
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	response, err := client.Do(req)
	if err != nil {
		if queryCtx.Err() != nil {
			return nil, queryCtx.Err()
		}
		return nil, errors.New("read Prometheus free capacity failed")
	}
	defer response.Body.Close()
	const maxOutput = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxOutput+1))
	if len(body) > maxOutput {
		return nil, errors.New("oversized Prometheus response exceeds the 1 MiB limit")
	}
	if queryCtx.Err() != nil {
		return nil, queryCtx.Err()
	}
	if err != nil {
		return nil, errors.New("read Prometheus free capacity failed")
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read Prometheus free capacity: HTTP %d", response.StatusCode)
	}
	return body, nil
}

func hardwarePrometheusSample(pair []json.RawMessage, now int64) (float64, error) {
	var evalTime float64
	var rawValue string
	if len(pair) != 2 || json.Unmarshal(pair[0], &evalTime) != nil || evalTime != float64(now) ||
		json.Unmarshal(pair[1], &rawValue) != nil {
		return 0, errors.New("malformed or misaligned Prometheus free capacity sample")
	}
	value, err := strconv.ParseFloat(rawValue, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, errors.New("invalid Prometheus free capacity value")
	}
	return value, nil
}
