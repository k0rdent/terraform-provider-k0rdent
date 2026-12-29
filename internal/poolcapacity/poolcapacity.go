// Package poolcapacity reads how many free servers a landscape's capacity pools
// have, from the metrics the platform exports.
package poolcapacity

import (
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
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

const requestTimeout = 15 * time.Second

// MaxAge is how old a count from Free can be. The pinned infrastructure service
// uses the OTel default of one minute.
const MaxAge = 2 * time.Minute

var poolLabel = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Pool is a capacity pool, with the servers a run declared and those free now.
type Pool struct {
	Provider    string
	Region      string
	MachineType string
	Required    int64
	Free        int64
}

// ParsePools reads the declared pools of a region, as provider/machine_type=count.
func ParsePools(region, spec string) ([]Pool, error) {
	if !poolLabel.MatchString(region) {
		return nil, errors.New("K0RDENT_REGION must name the region being tested")
	}

	var pools []Pool
	seen := make(map[string]bool)
	for _, entry := range strings.Fields(spec) {
		key, count, _ := strings.Cut(entry, "=")
		provider, machineType, _ := strings.Cut(key, "/")
		n, err := strconv.ParseInt(count, 10, 32)
		if err != nil || n < 1 ||
			!poolLabel.MatchString(provider) || !poolLabel.MatchString(machineType) {
			return nil, errors.New("REAL_API_CAPACITY_POOLS entries must use provider/machine_type=node_count")
		}
		if seen[key] {
			return nil, errors.New("REAL_API_CAPACITY_POOLS contains a duplicate pool")
		}
		seen[key] = true
		pools = append(pools, Pool{Provider: provider, Region: region, MachineType: machineType, Required: n})
	}
	if len(pools) == 0 {
		return nil, errors.New("set REAL_API_CAPACITY_POOLS to at least one hardware capacity pool")
	}
	return pools, nil
}

func queryEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		strings.HasSuffix(u.Path, "/api/v1/query") {
		host := u.Hostname()
		local := host == "localhost" || net.ParseIP(host).IsLoopback()
		if u.Scheme == "https" || (u.Scheme == "http" && local) {
			return u, nil
		}
	}
	return nil, errors.New("REAL_API_PROMETHEUS_URL must be the scoped Prometheus /api/v1/query URL over HTTPS")
}

// Prometheus reads the platform's count of free servers.
type Prometheus struct {
	endpoint *url.URL
	token    string
}

// New checks the query endpoint and the token it takes, if any.
func New(endpoint, token string) (Prometheus, error) {
	u, err := queryEndpoint(endpoint)
	if err != nil {
		return Prometheus{}, err
	}
	if strings.ContainsAny(token, "\r\n\x00") {
		return Prometheus{}, errors.New("REAL_API_PROMETHEUS_TOKEN is not a valid bearer header value")
	}
	return Prometheus{endpoint: u, token: token}, nil
}

// Free reports how many servers in the pool are available for a new
// reservation.
func (p Prometheus) Free(ctx context.Context, pool Pool, now int64) (int64, error) {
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
		if source <= float64(now)-MaxAge.Seconds() || source > float64(now) {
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

type queryReply struct {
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

func (p Prometheus) query(ctx context.Context, pool Pool, query string, now int64) (map[string]float64, error) {
	endpoint := *p.endpoint
	endpoint.RawQuery = url.Values{"query": {query}, "time": {strconv.FormatInt(now, 10)}}.Encode()
	body, err := p.readQuery(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	var reply queryReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, errors.New("decode Prometheus free capacity failed")
	}
	if reply.Status != "success" || reply.Data.ResultType != "vector" || len(reply.Warnings) != 0 {
		return nil, errors.New("expected a complete free capacity vector from Prometheus")
	}
	if len(reply.Data.Result) == 0 {
		return nil, errors.New("no free capacity series for the requested pool")
	}

	samples := make(map[string]float64, len(reply.Data.Result))
	for _, row := range reply.Data.Result {
		if row.Metric["kind"] != "free" || row.Metric["provider"] != pool.Provider ||
			row.Metric["region"] != pool.Region || row.Metric["machine_type"] != pool.MachineType {
			return nil, errors.New("a series is outside the requested free capacity pool")
		}
		value, err := sampleValue(row.Value, now)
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

func (p Prometheus) readQuery(ctx context.Context, endpoint url.URL) ([]byte, error) {
	queryCtx, cancel := context.WithTimeout(ctx, requestTimeout)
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

func sampleValue(pair []json.RawMessage, now int64) (float64, error) {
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
