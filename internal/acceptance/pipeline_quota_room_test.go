package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const quotaOrganization = "REAL_API_ORGANIZATION_ID"

// awaitQuotaRoom waits until the project's quota has room for a small cluster.
// The platform can refuse a create for a while after a deleted cluster answers
// 404. The provider sends its create once, so the wait comes before the plan.
// A run that doesn't name the organization can't read the quota, and goes on.
// With a node budget, a deleted cluster also has to leave room in that, however
// much more the quota allows. The wait is as long as the release runner's own.
func awaitQuotaRoom(t *testing.T) {
	t.Helper()
	awaitCreateRoom(t, 0)
}

// awaitCreateRoom also checks free servers for a replacement on hardware.
func awaitCreateRoom(t *testing.T, servers int64) {
	t.Helper()
	if realAPI && os.Getenv(poolcapacity.SourceSetting) != "" {
		if err := reservationRoom(t.Context(), max(1, servers), quotaRoomWaits, t.Logf); err != nil {
			t.Fatal(err)
		}
		return
	}
	org := os.Getenv(quotaOrganization)
	if !realAPI || org == "" {
		return
	}
	credential := k0rdent.NewServiceAccountCredential(os.Getenv(provider.EnvVar("CLIENT_ID")), os.Getenv(provider.EnvVar("CLIENT_SECRET")), nil)
	api, err := k0rdent.New(endpoint, k0rdent.WithCredential(credential), k0rdent.WithUserAgent(apiaudit.HarnessUserAgent),
		k0rdent.WithTransport(harnessHTTP.Transport), k0rdent.WithTimeout(harnessCallLimit))
	if err != nil {
		t.Fatal(err)
	}
	var nodePool string
	if servers > 0 && pipelineOnHardware() && os.Getenv("REAL_API_PROMETHEUS_URL") != "" {
		nodePool = pipelineNodePool(t)
	}
	if err := quotaRoom(t.Context(), api, org, accProject, os.Getenv("REAL_API_NODE_BUDGET"), nodePool, quotaRoomWaits, t.Logf); err != nil {
		t.Fatal(err)
	}
}

// reservationRoom waits for enough free servers in the organization's
// reservation. A server comes back some time after its cluster is gone.
func reservationRoom(ctx context.Context, servers int64, wait quotaWaits, logf func(string, ...any)) error {
	return awaitRoom(ctx, "the reservation", wait, logf, func() (bool, error) {
		pool, _, err := poolcapacity.ReadReservation(ctx, os.Getenv, nil)
		if err != nil && !errors.Is(err, poolcapacity.ErrReservationUnread) {
			err = fmt.Errorf("%w: %w", errRoomSetting, err)
		}
		return pool.Free >= servers, err
	})
}

// errRoomSetting ends the wait for room at once, since waiting can't fix it.
var errRoomSetting = errors.New("the capacity settings are wrong")

// quotaWaits are how long to wait for room and how long to go on without a
// reading.
type quotaWaits struct{ room, outage, pause time.Duration }

var quotaRoomWaits = quotaWaits{hardwareturn.ServerWait, hardwareturn.OutageLimit, seedQuotaPause}

func quotaRoom(ctx context.Context, api *k0rdent.ClientWithResponses, org, project, budget, nodePool string, wait quotaWaits, logf func(string, ...any)) error {
	what := "the project's node quota"
	if nodePool != "" {
		what = "the project's capacity"
	}
	return awaitRoom(ctx, what, wait, logf, func() (bool, error) {
		room, err := roomFor(ctx, api, org, project, budget)
		if err != nil || !room || nodePool == "" {
			return room, err
		}
		return roomForMachines(ctx, api, nodePool)
	})
}

func roomForMachines(ctx context.Context, api *k0rdent.ClientWithResponses, nodePool string) (bool, error) {
	needs, err := replacementMachines(ctx, api, nodePool)
	if err != nil {
		return false, err
	}
	pools, err := readMachinePoolServers(ctx, needs)
	if err != nil {
		return false, err
	}
	free := make(map[string]int64, len(needs))
	for _, pool := range pools {
		free[pool.MachineType] += pool.Free
	}
	room := true
	for machine, count := range needs {
		available, declared := free[machine]
		if !declared {
			return false, fmt.Errorf("%w: REAL_API_CAPACITY_POOLS has no pool for machine type %s", errRoomSetting, machine)
		}
		room = room && available >= count
	}
	return room, nil
}

// replacementMachines sizes the seed using the ClusterType's defaults for
// pools that the fixture doesn't override.
func replacementMachines(ctx context.Context, api *k0rdent.ClientWithResponses, nodePool string) (map[string]int64, error) {
	var configured map[string]struct {
		NodeCount int `json:"node_count"`
	}
	if err := json.Unmarshal([]byte(nodePool), &configured); err != nil {
		return nil, fmt.Errorf("%w: read ACC_REAL_PIPELINE_NODE_POOL: %w", errRoomSetting, err)
	}
	result, err := api.GetClusterTypeWithResponse(ctx, accRegion, path.Base(clusterTypeRef), nil)
	if err != nil {
		return nil, fmt.Errorf("read the replacement cluster type: %w", err)
	}
	if result.JSON200 == nil {
		return nil, fmt.Errorf("read the replacement cluster type: HTTP %d", result.StatusCode())
	}
	needs := make(map[string]int64)
	for _, pool := range result.JSON200.NodePools {
		override, set := configured[pool.Id]
		if !set && pool.NodeCountDefault == nil {
			return nil, fmt.Errorf("%w: set node_count for pool %s in ACC_REAL_PIPELINE_NODE_POOL", errRoomSetting, pool.Id)
		}
		count := override.NodeCount
		if !set {
			count = int(*pool.NodeCountDefault)
		}
		if count > 0 {
			needs[path.Base(pool.MachineType)] += int64(count)
		}
		delete(configured, pool.Id)
	}
	if len(configured) > 0 {
		return nil, fmt.Errorf("%w: ACC_REAL_PIPELINE_NODE_POOL names a pool missing from the replacement cluster type", errRoomSetting)
	}
	return needs, nil
}

func awaitRoom(ctx context.Context, what string, wait quotaWaits, logf func(string, ...any), read func() (bool, error)) error {
	full, unread := time.Now(), time.Time{}
	for {
		began := time.Now()
		room, err := read()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errRoomSetting):
			return err
		case err != nil:
			// Exclude time without quota readings from the wait for capacity because
			// availability was unknown.
			if unread.IsZero() {
				unread = began
			}
			if time.Since(unread) >= wait.outage {
				return fmt.Errorf("before the create, for %s: %w", wait.outage, err)
			}
			full = time.Now()
		case room:
			return nil
		case time.Since(full) >= wait.room:
			return fmt.Errorf("%s still has no room for a create after %s", what, wait.room)
		}
		if err == nil {
			unread = time.Time{}
		}
		logf("%s has no room yet, or can't be read (%v). Reading it again in %s", what, err, wait.pause)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait.pause):
		}
	}
}

// roomFor checks whether the quota and any configured budget allow another
// cluster. Missing usage prevents the check from confirming available capacity.
func roomFor(ctx context.Context, api *k0rdent.ClientWithResponses, org, project, budget string) (bool, error) {
	headroom, err := realapi.ProjectNodeHeadroom(ctx, api, org, project)
	if err != nil || headroom == nil || *headroom <= 0 || budget == "" {
		return headroom == nil || *headroom > 0, err
	}
	most, err := strconv.ParseInt(budget, 10, 64)
	if err != nil {
		return false, fmt.Errorf("read the node budget: %w", err)
	}
	quota, err := realapi.ProjectNodeQuota(ctx, api, org, project)
	if err == nil && quota.Used == nil {
		err = errors.New("the project's quota doesn't say how many nodes it counts")
	}
	return err == nil && *quota.Used < most, err
}

// lost fails the first readings, and silent leaves out what they count.
func lost(first int32) func(int32) string {
	return func(read int32) string {
		if read <= first {
			return ""
		}
		return "usual"
	}
}

func silent(first int32) func(int32) string {
	return func(read int32) string {
		if read > first {
			return "usual"
		}
		return `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":2,"scopes":[{"scope":"tenant","targetId":"org"},{"scope":"project","targetId":"demo","limit":8,"headroom":2}]}]}`
	}
}

// TestTheQuotaWaitIsAsLongAsTheRunners checks that the test allows at least as
// much time for quota release and outages as the runner.
func TestTheQuotaWaitIsAsLongAsTheRunners(t *testing.T) {
	t.Parallel()
	if quotaRoomWaits.room < hardwareturn.ReleaseLimit || quotaRoomWaits.room < hardwareturn.ServerWait || quotaRoomWaits.outage < hardwareturn.OutageLimit {
		t.Errorf("the fixture waits %+v", quotaRoomWaits)
	}
}

func TestACreateWaitsForQuotaRoom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		full  int32
		reads int32
		want  string
		limit int
		most  string
		fails func(read int32) string // what a reading says instead
	}{
		{"an outage", 0, 5, "", 3, "", lost(4)},
		{"an outage that stays", 0, 0, "HTTP 503", 3, "", lost(1 << 30)},
		{"no usage for a while", 0, 6, "", 8, "3", silent(4)},
		{"never any usage", 0, 0, "doesn't say how many", 8, "3", silent(1 << 30)},
		{"room at once", 0, 1, "", 3, "", nil},
		{"room after a delete settled", 3, 4, "", 3, "", nil},
		{"never any room", 1 << 30, 0, "still has no room", 3, "", nil},
		{"a larger quota, and room in the budget", 0, 2, "", 8, "3", nil},
		{"a larger quota, and a budget full until a delete settled", 3, 4, "", 8, "3", nil},
		{"a larger quota, and a budget that stays full", 1 << 30, 0, "still has no room", 8, "3", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					if _, err := fmt.Fprint(w, `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`); err != nil {
						t.Errorf("answer the token request: %v", err)
					}
					return
				}
				used, read := 3, reads.Add(1)
				if read > tc.full {
					used = 2
				}
				if tc.fails != nil {
					if body := tc.fails(read); body == "" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					} else if body != "usual" {
						_, _ = fmt.Fprint(w, body)
						return
					}
				}
				_, _ = fmt.Fprintf(w, `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":%[1]d,"bindingScope":"project",
					"scopes":[{"scope":"tenant","targetId":"org"},{"scope":"project","targetId":"demo","limit":%[3]d,"used":%[2]d,"headroom":%[1]d}]}]}`, tc.limit-used, used, tc.limit)
			}))
			defer server.Close()
			api, err := k0rdent.New(server.URL, k0rdent.WithCredential(k0rdent.NewServiceAccountCredential("id", "quota-client-secret-1", nil)))
			if err != nil {
				t.Fatal(err)
			}
			err = quotaRoom(t.Context(), api, "org", "demo", tc.most, "", quotaWaits{time.Second, time.Second, 5 * time.Millisecond}, t.Logf)
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
			if tc.reads != 0 && reads.Load() != tc.reads {
				t.Errorf("read the quota %d times, want %d", reads.Load(), tc.reads)
			}
		})
	}
}
