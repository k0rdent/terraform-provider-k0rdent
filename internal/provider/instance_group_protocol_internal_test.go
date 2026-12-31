package provider

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type inProcessGroupProvider struct {
	*aiProvider
	meta *Meta
}

func (p inProcessGroupProvider) Configure(_ context.Context, _ provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	p.meta.plannedIDs = plannedIDs{} // Each walk starts without one.
	resp.ResourceData = p.meta
}

// groupConfig lists the pools with configured sizes and the hosts selected for
// release from the `hosts` pool.
type groupConfig struct {
	sizes   map[string]int
	release []string
}

func groupProtocol(t *testing.T, wire http.RoundTripper, timeout time.Duration) func(groupConfig) *protocolRun {
	t.Helper()
	const endpoint = "https://api.example.test"
	client, err := k0rdent.New(endpoint, k0rdent.WithTransport(wire))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Interval: time.Millisecond, Timeout: timeout, ProvisionalFailureWindow: 20 * time.Millisecond}}
	p := inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	return func(config groupConfig) *protocolRun {
		cfg := opsGroup("active")
		if _, resize := wire.(*resizePlatform); resize {
			cfg["cluster_type_resolved"] = str(resizeClusterType)
		}
		delete(cfg, "ssh_access")
		cfg["uid"] = str(identityHeld)
		pools := make(map[string]tftypes.Value, len(config.sizes))
		for name, size := range config.sizes {
			pools[name] = tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, size)})
		}
		cfg["node_pool"] = tftypes.NewValue(tftypes.Map{ElementType: pool}, pools)
		if len(config.release) != 0 {
			set := tftypes.Set{ElementType: tftypes.String}
			values := make([]tftypes.Value, 0, len(config.release))
			for _, id := range config.release {
				values = append(values, str(id))
			}
			cfg["release_instances"] = tftypes.NewValue(tftypes.Map{ElementType: set},
				map[string]tftypes.Value{"hosts": tftypes.NewValue(set, values)})
		}
		return newProtocolRunWithProvider(t, endpoint, instanceGroupResourceSuffix, cfg, nil, p)
	}
}

func requireFixtureType[T any](t *testing.T, raw any) T {
	t.Helper()
	value, ok := raw.(T)
	if !ok {
		t.Fatalf("expected fixture value of type %T, got %T (%v)", value, raw, raw)
	}
	return value
}
