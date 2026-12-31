package acceptance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindtarget"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

// serverReturn checks that the pool gets a cluster's server back when the
// cluster is deleted while it's creating. The platform can answer 404 for the
// cluster and keep its server.
type serverReturn struct {
	// free reads the free servers of each capacity pool. It's nil where no real
	// servers are at stake.
	free func(context.Context) ([]poolcapacity.Pool, error)
	// settle is how long after the 404 a count can still leave out what the
	// cluster took. limit is how long the server may take after that.
	settle, limit, pause time.Duration
	cluster              *pipelineRun // the cluster the current check made
	whole                bool         // the pool is a reservation, which has to be all free before and after
	lost                 string       // why no further check may start
}

// poolServers reads the pools that the hardware runner declares. On kind and on
// the fake a cluster holds no real server. A deleted cluster's server is wiped
// before it's free, which took about 25 minutes both times it was measured. The
// check has the runner's own limit for that, so a slow wipe isn't a lost server.
func poolServers() *serverReturn {
	s := &serverReturn{settle: poolcapacity.MaxAge + time.Minute, limit: hardwareturn.ReleaseLimit, pause: 30 * time.Second}
	s.whole = os.Getenv(poolcapacity.SourceSetting) != ""
	if pipelineOnHardware() {
		s.free = readPoolServers
	}
	return s
}

func pipelineOnHardware() bool {
	return realAPI && !kindtarget.IsLocalPipeline(endpoint, os.Getenv("REAL_API_KUBE_CONTEXT"))
}

func readPoolServers(ctx context.Context) ([]poolcapacity.Pool, error) {
	if os.Getenv(poolcapacity.SourceSetting) != "" {
		pool, total, err := poolcapacity.ReadReservation(ctx, os.Getenv, nil)
		if err != nil {
			return nil, err
		}
		pool.Required = total // every reserved server, however few the run declared
		return []poolcapacity.Pool{pool}, nil
	}
	return readMachinePoolServers(ctx, nil)
}

func readMachinePoolServers(ctx context.Context, needs map[string]int64) ([]poolcapacity.Pool, error) {
	pools, err := poolcapacity.ParsePools(accRegion, os.Getenv("REAL_API_CAPACITY_POOLS"))
	if err != nil {
		return nil, err
	}
	if needs != nil {
		pools = slices.DeleteFunc(pools, func(pool poolcapacity.Pool) bool { return needs[pool.MachineType] == 0 })
	}
	reader, err := poolcapacity.New(os.Getenv("REAL_API_PROMETHEUS_URL"), os.Getenv("REAL_API_PROMETHEUS_TOKEN"))
	if err != nil {
		return nil, err
	}
	for i, pool := range pools {
		if pools[i].Free, err = reader.Free(ctx, pool, time.Now().Unix()); err != nil {
			return nil, fmt.Errorf("free servers of %s: %w", pool.MachineType, err)
		}
	}
	return pools, nil
}

// follow counts the free servers before t creates its cluster, and again once
// t's cleanup has confirmed the cluster gone. Call it before anything that makes
// the cluster, so that its check runs after the cluster's own cleanup. A failed
// check gets followed too, since its cleanup deletes the cluster just as early.
func (s *serverReturn) follow(t *testing.T) {
	t.Helper()
	s.cluster = nil
	if s.lost != "" {
		t.Fatalf("not started, %s", s.lost)
	}
	if s.free == nil && pipelineOnHardware() {
		t.Fatal("not started, because nothing reads the free servers of this landscape")
	}
	var before []poolcapacity.Pool
	if s.free != nil {
		var err error
		if before, err = s.baseline(t.Context()); err != nil {
			if errors.Is(err, errServersMissing) {
				s.lost = "not all reserved servers came back from earlier work"
				t.Fatalf("not started, because reserved servers are still missing before the create. Free: %s", describePools(before))
			}
			s.lost = "the free servers couldn't be read"
			t.Fatalf("not started, because the free servers can't be read before the create: %v", err)
		}
		t.Logf("free servers before the create: %s", describePools(before))
	}
	t.Cleanup(func() {
		switch p := s.cluster; {
		case p == nil || p.recorder.createCount() == 0:
		case !p.confirmedGone:
			s.lost = fmt.Sprintf("the cluster %s wasn't confirmed gone, so its server may still be in use", p.describeOwned())
		case s.free != nil:
			if err := s.await(context.Background(), before, p.describeOwned()); err != nil {
				s.lost = "an earlier check's server didn't come back to the pool, or that can't be told"
				t.Error(err)
			}
		}
	})
}

// baseline counts the free servers before a create. A server of earlier work that
// comes back later would hide a missing one, so a reservation has to be all free.
func (s *serverReturn) baseline(ctx context.Context) ([]poolcapacity.Pool, error) {
	if s.whole {
		return s.count(ctx, s.limit, allFree)
	}
	return s.count(ctx, s.settle, func([]poolcapacity.Pool) bool { return true })
}

func allFree(pools []poolcapacity.Pool) bool {
	return !slices.ContainsFunc(pools, func(pool poolcapacity.Pool) bool { return pool.Free != pool.Required })
}

// await returns nil once every pool has as many free servers as before. A
// reservation has to be all free again too, in case it got another server.
func (s *serverReturn) await(ctx context.Context, before []poolcapacity.Pool, cluster string) error {
	// An older sample can predate the cluster, and would show its server as free.
	<-time.After(s.settle)
	after, err := s.count(ctx, s.limit, func(now []poolcapacity.Pool) bool {
		for i, pool := range before {
			if now[i].Free < pool.Free {
				return false
			}
		}
		return !s.whole || allFree(now)
	})
	const unknown = "Other people use this pool too, so this test can't tell whose servers are missing. No further cluster is deleted while it's creating."
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errServersMissing):
		return fmt.Errorf("the pool didn't get its servers back within %s of the delete of %s. Free before the create: %s. Free after the delete: %s. %s",
			s.settle+s.limit, cluster, describePools(before), describePools(after), unknown)
	default:
		return fmt.Errorf("the free servers can't be read after the delete of %s: %w. Free before the create: %s. Free after the delete: unknown. %s",
			cluster, err, describePools(before), unknown)
	}
}

var errServersMissing = errors.New("servers are missing")

// count reads the free servers until enough accepts them, and returns the last
// reading. Its error is that of the last reading, or errServersMissing.
func (s *serverReturn) count(ctx context.Context, limit time.Duration, enough func([]poolcapacity.Pool) bool) ([]poolcapacity.Pool, error) {
	for deadline := time.Now().Add(limit); ; {
		pools, err := s.free(ctx)
		if err == nil && enough(pools) {
			return pools, nil
		}
		if err == nil {
			err = errServersMissing
		}
		if time.Now().Add(s.pause).After(deadline) {
			return pools, err
		}
		if stop := waitCleanupPoll(ctx, s.pause); stop != nil {
			return pools, errors.Join(stop, err)
		}
	}
}

func describePools(pools []poolcapacity.Pool) string {
	var counts []string
	for _, pool := range pools {
		counts = append(counts, fmt.Sprintf("%d of %s", pool.Free, pool.MachineType))
	}
	return strings.Join(counts, ", ")
}
