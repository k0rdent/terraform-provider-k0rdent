package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindtarget"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	failedCreatePoolEnv    = "ACC_REAL_PIPELINE_FAILED_CREATE_POOL"
	failedCreateBlockerEnv = "ACC_REAL_PIPELINE_FAILED_CREATE_BLOCKER"
)

type failedCreateMode struct {
	pool    string
	blocker bool
}

func TestFailedCreateModesSkipHardware(t *testing.T) {
	saved, record := realAPI, matrixFile
	realAPI = true
	// This exercises a guard in isolation, outside the acceptance matrix.
	matrixFile = ""
	t.Cleanup(func() {
		realAPI, matrixFile = saved, record
	})
	t.Setenv(provider.EnvVar("ENDPOINT"), "https://hardware.invalid")
	t.Setenv("REAL_API_KUBE_CONTEXT", "kind-preview")
	t.Setenv(failedCreateBlockerEnv, "1")
	t.Setenv(failedCreatePoolEnv, "")
	reached := false
	t.Run("failed-create", func(t *testing.T) {
		_ = failedCreateModes(t)
		reached = true
	})
	if reached {
		t.Fatal("failed-create mode was available against a hardware endpoint")
	}
}

func failedCreateModes(t *testing.T) failedCreateMode {
	t.Helper()
	if !realAPI {
		return failedCreateMode{}
	}
	if !kindtarget.IsLocalPipeline(os.Getenv(provider.EnvVar("ENDPOINT")), os.Getenv("REAL_API_KUBE_CONTEXT")) {
		skipTest(t, "failed-create recovery requires a local kind stack")
	}
	mode, err := parseFailedCreateMode(os.Getenv(failedCreatePoolEnv), os.Getenv(failedCreateBlockerEnv))
	if err != nil {
		t.Fatal(err)
	}
	return mode
}

func parseFailedCreateMode(pool, blocker string) (failedCreateMode, error) {
	if pool != "" && blocker != "" && blocker != "0" {
		return failedCreateMode{}, errors.New("set the failed-create pool or enable the blocker, not both")
	}
	return failedCreateMode{pool: pool, blocker: pool == "" && blocker != "0"}, nil
}

func (m failedCreateMode) fixtureCreates() int {
	if m.blocker {
		return 1
	}
	return 0
}

func (m failedCreateMode) configure(p *pipelineRun) {
	p.t.Helper()
	if !realAPI {
		return
	}
	pool := m.pool
	if pool == "" {
		pool = os.Getenv("ACC_REAL_PIPELINE_NODE_POOL")
	}
	if pool == "" {
		pool = p.catalogPoolMinima()
	}
	if _, err := capacityPoolCounts(pool); err != nil {
		p.t.Fatalf("invalid failed-create pools: %v", err)
	}
	p.addEnv("TF_VAR_node_pool", pool)
}

func (p *pipelineRun) catalogPoolMinima() string {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	_, raw := p.api(ctx, http.MethodGet, clusterTypeRef, nil, http.StatusOK)
	var catalog struct {
		NodePools []struct {
			ID  string `json:"id"`
			Min int    `json:"nodeCountMin"`
		} `json:"nodePools"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		p.t.Fatalf("cannot read cluster type pool minima: %v", err)
	}
	pools := make(map[string]map[string]int, len(catalog.NodePools))
	for _, pool := range catalog.NodePools {
		pools[pool.ID] = map[string]int{"node_count": pool.Min}
	}
	return string(mustJSON(p.t, pools))
}

type capacityPool struct {
	ID    string `json:"id"`
	Count int    `json:"nodeCount"`
}

func capacityPoolCounts(config string) ([]capacityPool, error) {
	var pools map[string]struct {
		Count *int `json:"node_count"`
	}
	if err := json.Unmarshal([]byte(config), &pools); err != nil {
		return nil, err
	}
	if len(pools) == 0 {
		return nil, errors.New("expected a nonempty pool map")
	}
	result := make([]capacityPool, 0, len(pools))
	for id, pool := range pools {
		if id == "" || pool.Count == nil || *pool.Count < 0 {
			return nil, errors.New("each pool needs an ID and nonnegative node_count")
		}
		result = append(result, capacityPool{ID: id, Count: *pool.Count})
	}
	return result, nil
}

func (p *pipelineRun) startCapacityBlocker() func() {
	p.t.Helper()
	pools, err := capacityPoolCounts(p.tfInput("node_pool"))
	if err != nil {
		p.t.Fatal(err)
	}
	name := p.name + "-b"
	b := capacityBlocker{
		name: name, path: clusterAPIPath(name), token: pipelineRandomHex(p.t, 32),
		last: "not yet seen", window: time.Until(pipelineDeadline(p.t)),
		now: time.Now, pause: time.Second, sleep: time.Sleep, logf: p.t.Logf,
		api: capacityAPI{endpoint: p.recorder.endpoint, client: harnessHTTP, token: mintRealTokenContext, now: time.Now},
	}
	b.requireAbsent(p.t)
	// Stop signals remain captured during reconciliation, including a second
	// signal while a write or its confirming read is in flight.
	interrupted, stop := capacitySignals(nil)
	var once sync.Once
	remove := func() { once.Do(func() { b.finish(interrupted, p.t, stop) }) }
	p.t.Cleanup(remove)
	if err := b.create(interrupted, capacityPayload(name, p.tfInput("cluster_type"), b.token, pools)); err != nil {
		p.t.Fatal(err)
	}
	p.t.Logf("capacity blocker ready: %s", b.description())
	return remove
}

func capacityPayload(name, clusterType, token string, pools []capacityPool) map[string]any {
	return map[string]any{"id": name, "displayName": name, "clusterType": clusterType,
		"nodePools": pools, "tags": map[string]string{createTokenKey: token}}
}

// capacitySignals can acknowledge delivery from the same subscription that protects cleanup.
func capacitySignals(delivered chan<- os.Signal) (context.Context, context.CancelFunc) {
	interrupted, interrupt := context.WithCancelCause(context.Background())
	watching, stopWatching := context.WithCancel(context.Background())
	incoming := make(chan os.Signal, 1)
	signal.Notify(incoming, os.Interrupt, syscall.SIGTERM)
	go func() {
		for {
			select {
			case <-watching.Done():
				return
			case sig := <-incoming:
				interrupt(errors.New(sig.String() + " signal received"))
				select {
				case delivered <- sig:
				default:
				}
			}
		}
	}()
	return interrupted, func() {
		interrupt(nil)
		signal.Stop(incoming)
		stopWatching()
	}
}

func (b *capacityBlocker) finish(interrupted context.Context, t *testing.T, stop context.CancelFunc) {
	t.Helper()
	defer stop()
	if err := b.remove(); err != nil {
		t.Fatalf("capacity blocker cleanup: %v", err)
	}
	t.Logf("capacity blocker confirmed absent with a fresh 404: %s", b.description())
	if interrupted.Err() != nil {
		t.Fatal("interrupted while the capacity blocker was held")
	}
}

func (b *capacityBlocker) requireAbsent(t *testing.T) {
	t.Helper()
	_, err := b.api.request(context.Background(), b.now().Add(45*time.Second), http.MethodGet, b.path, nil, http.StatusNotFound)
	if err != nil {
		t.Fatal(err)
	}
}

func (p *pipelineRun) tfInput(name string) string {
	for i := len(p.env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(p.env[i], "TF_VAR_"+name+"="); ok {
			return value
		}
	}
	return ""
}
