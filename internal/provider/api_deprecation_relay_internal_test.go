package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const lateRelayDeprecationDate = "Deprecation date 2023-06-30T23:59:59Z"
const lateRelaySunsetDate = "Sunset date 2033-12-31T23:59:59Z"
const lateRelayOperation = "getClusterKubeconfig"

func TestLateRelayDeprecationNoticeAtValidation(t *testing.T) {
	relay := openDeprecationRelay(t, false)
	requestDone := relay.startRefresh(t)
	relay.platform.release()
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
	req := &tfprotov6.ValidateEphemeralResourceConfigRequest{TypeName: relay.closeReq.TypeName, Config: relay.config}
	resp, err := relay.protocol.ValidateEphemeralResourceConfig(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	assertPlatformDeprecationWarning(t, resp.Diagnostics, lateRelayOperation, lateRelayDeprecationDate, lateRelaySunsetDate)
	again, err := relay.protocol.ValidateEphemeralResourceConfig(t.Context(), req)
	if err != nil || len(again.Diagnostics) != 0 {
		t.Fatalf("repeated validation returned %v, %v", again, err)
	}
}

func TestLateRelayDeprecationNoticeAtClose(t *testing.T) {
	relay := openDeprecationRelay(t, true)
	relay.startRefresh(t)
	// Let the canceled request handler finish before the transport returns
	// headers to the independent refresh goroutine.
	timer := time.AfterFunc(100*time.Millisecond, relay.platform.release)
	defer timer.Stop()
	resp, err := relay.protocol.CloseEphemeralResource(t.Context(), relay.closeReq)
	if err != nil {
		t.Fatal(err)
	}
	assertPlatformDeprecationWarning(t, resp.Diagnostics, lateRelayOperation, lateRelayDeprecationDate, lateRelaySunsetDate)
}

func TestLateRelayDeprecationNoticeAtStop(t *testing.T) {
	relay := openDeprecationRelay(t, false)
	requestDone := relay.startRefresh(t)
	relay.platform.release()
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	ctx := tflogtest.RootLogger(t.Context(), &log)
	for range 2 {
		resp, err := relay.protocol.StopProvider(ctx, &tfprotov6.StopProviderRequest{})
		if err != nil || resp.Error != "" {
			t.Fatalf("stop returned %v, %v", resp, err)
		}
	}
	if strings.Count(log.String(), "Platform published a deprecation notice for "+lateRelayOperation) != 1 ||
		!strings.Contains(log.String(), lateRelayDeprecationDate) || !strings.Contains(log.String(), lateRelaySunsetDate) {
		t.Fatalf("expected one late warning in the provider log, got %s", log.String())
	}
	if strings.Contains(log.String(), unregisteredNoticePath) {
		t.Errorf("late warning logged the platform link target: %s", log.String())
	}
}

// Terraform sends StopProvider at the first interrupt and closes an ephemeral
// resource last, so work that is still finishing needs the relay in between.
func TestRelayStaysOpenFromStopToClose(t *testing.T) {
	relay := openDeprecationRelay(t, false)
	requestDone := relay.startRefresh(t)
	relay.platform.release()
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
	if _, err := relay.protocol.StopProvider(t.Context(), &tfprotov6.StopProviderRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := useDeprecationRelay(t.Context(), relay.conn); err != nil {
		t.Fatalf("the relay refused a request between stop and close: %v", err)
	}
	if _, err := relay.protocol.CloseEphemeralResource(t.Context(), relay.closeReq); err != nil {
		t.Fatal(err)
	}
	if err := useDeprecationRelay(t.Context(), relay.conn); err == nil {
		t.Fatal("the relay still answers after close")
	}
}

type deprecationRelayProvider struct {
	aiProvider
	meta *Meta
}

func (p *deprecationRelayProvider) Configure(_ context.Context, _ provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	resp.EphemeralResourceData = p.meta
}

type deprecationRelayPlatform struct {
	body           string
	calls          atomic.Int32
	refreshStarted chan struct{}
	released       chan struct{}
	release        func()
	waitOnCancel   bool
}

func (p *deprecationRelayPlatform) RoundTrip(req *http.Request) (*http.Response, error) {
	header := http.Header{"Content-Type": {"application/yaml"}}
	body := p.body
	if p.calls.Add(1) > 1 {
		close(p.refreshStarted)
		select {
		case <-p.released:
		case <-req.Context().Done():
			if p.waitOnCancel {
				<-p.released
			}
		}
		header.Set("Deprecation", "@1688169599")
		header.Set("Sunset", "Sat, 31 Dec 2033 23:59:59 GMT")
		header.Set("Link", "<"+unregisteredNoticePath+">; rel=deprecation")
		body = strings.Replace(body, "training-token", "refreshed-token", 1)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

type openedDeprecationRelay struct {
	conn     kubeconfigConnection
	closeReq *tfprotov6.CloseEphemeralResourceRequest
	config   *tfprotov6.DynamicValue
	protocol tfprotov6.ProviderServer
	platform *deprecationRelayPlatform
}

func openDeprecationRelay(t *testing.T, waitOnCancel bool) openedDeprecationRelay {
	t.Helper()
	cluster := newRelayCluster(t)
	cluster.allow("refreshed-token")
	upstream := cluster.conn("training-token")
	released := make(chan struct{})
	platform := &deprecationRelayPlatform{
		body: strings.ReplaceAll(strings.Replace(twoContexts, "https://training.invalid:6443", upstream.Host, 1),
			b64(testCAPEM), b64(upstream.ClusterCACertificate)),
		refreshStarted: make(chan struct{}),
		released:       released,
		release:        sync.OnceFunc(func() { close(released) }),
		waitOnCancel:   waitOnCancel,
	}
	api, err := k0rdent.New("https://platform.invalid", k0rdent.WithTransport(loggingTransport{base: platform}))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: api, Region: "test", Project: "test", Wait: waitConfig{Timeout: 10 * time.Second}}
	protocol := WrapProtocolServer(providerserver.NewProtocol6(&deprecationRelayProvider{meta: meta})())
	schema, err := protocol.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	configured, err := protocol.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{
		Config: nullObjectWith(t, schema.Provider.ValueType(), nil),
	})
	if err != nil || len(configured.Diagnostics) != 0 {
		t.Fatalf("configure returned %v, %v", configured, err)
	}
	name := ResourceName(kubeconfigDataSourceSuffix)
	object, ok := schema.EphemeralResourceSchemas[name].ValueType().(tftypes.Object)
	if !ok {
		t.Fatal("ephemeral kubeconfig schema must be an object")
	}
	values := map[string]tftypes.Value{}
	for key, attr := range object.AttributeTypes {
		values[key] = tftypes.NewValue(attr, nil)
	}
	values["cluster_id"] = tftypes.NewValue(tftypes.String, "c1")
	values["relay"] = tftypes.NewValue(tftypes.Bool, true)
	config, err := tfprotov6.NewDynamicValue(object, tftypes.NewValue(object, values))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := protocol.OpenEphemeralResource(t.Context(), &tfprotov6.OpenEphemeralResourceRequest{
		TypeName: name, Config: &config,
	})
	if err != nil || len(opened.Diagnostics) != 0 {
		t.Fatalf("open returned %v, %v", opened, err)
	}
	closeReq := &tfprotov6.CloseEphemeralResourceRequest{TypeName: name, Private: opened.Private}
	t.Cleanup(func() {
		if _, closeErr := protocol.CloseEphemeralResource(context.Background(), closeReq); closeErr != nil {
			t.Error(closeErr)
		}
	})
	result, err := opened.Result.Unmarshal(object)
	if err != nil {
		t.Fatal(err)
	}
	if err := result.As(&values); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := values["raw"].As(&raw); err != nil {
		t.Fatal(err)
	}
	conn, warnings, _ := parseKubeconfigDetails(raw, false)
	if len(warnings) != 0 {
		t.Fatal(warnings)
	}
	return openedDeprecationRelay{conn: conn, closeReq: closeReq, config: &config, protocol: protocol, platform: platform}
}

func (r openedDeprecationRelay) startRefresh(t *testing.T) <-chan error {
	t.Helper()
	requestDone := make(chan error, 1)
	go func() {
		defer close(requestDone)
		requestDone <- useDeprecationRelay(t.Context(), r.conn)
	}()
	t.Cleanup(func() {
		r.platform.release()
		select {
		case err := <-requestDone:
			switch {
			case errors.Is(err, context.Canceled):
				t.Logf("relay request finished with %v", err)
			case err != nil:
				t.Errorf("relay request: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("relay request did not finish")
		}
	})
	select {
	case <-r.platform.refreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not start a refresh after the cluster returned 401")
	}
	return requestDone
}

func useDeprecationRelay(ctx context.Context, conn kubeconfigConnection) error {
	transport, err := relayUpstreamTransport(conn)
	if err != nil {
		return err
	}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, conn.Host+"/api", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+conn.Token)
	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}
