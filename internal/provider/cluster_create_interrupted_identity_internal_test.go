package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	pfw "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const foreignReadbackUID = "11111111-2222-4444-8888-111111111111"

// finalReadbackProvider serves a platform fixture through its own HTTP
// client. After the create's POST it answers `active`, and it hands the
// object's second GET, the final readback, to final, which may replace the
// answer and cancel the run.
type finalReadbackProvider struct {
	*aiProvider
	platform *slowPlatform
	final    func(*http.Response) (*http.Response, error)
	posted   atomic.Bool
	reads    atomic.Int32
}

func newFinalReadbackProvider(platform *slowPlatform, final func(*http.Response) (*http.Response, error)) *finalReadbackProvider {
	return &finalReadbackProvider{
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		platform:   platform, final: final,
	}
}

func (p *finalReadbackProvider) Configure(ctx context.Context, req pfw.ConfigureRequest, resp *pfw.ConfigureResponse) {
	p.aiProvider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	meta, ok := resp.ResourceData.(*Meta)
	if !ok {
		p.platform.t.Fatalf("unexpected provider resource data type %T", resp.ResourceData)
	}
	client, err := k0rdent.NewClientWithResponses("http://127.0.0.1", k0rdent.WithHTTPClient(p))
	if err != nil {
		p.platform.t.Fatal(err)
	}
	meta.Client = client
	meta.Wait.OwnedVPCWindow = 0
}

func (p *finalReadbackProvider) Do(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	p.platform.handler().ServeHTTP(rec, req)
	resp := rec.Result()
	if req.Method == http.MethodPost && resp.StatusCode == http.StatusCreated {
		p.posted.Store(true)
		p.platform.set("active")
		return resp, nil
	}
	if !p.posted.Load() || req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/"+p.platform.id) {
		return resp, nil
	}
	if p.reads.Add(1) != 2 {
		return resp, nil
	}
	return p.final(resp)
}

// withForeignUID answers the final readback in full with another UID, then
// cancels the run when cancel isn't nil. It saves the UID it replaced.
func withForeignUID(cancel context.CancelFunc, replaced *string) func(*http.Response) (*http.Response, error) {
	return func(resp *http.Response) (*http.Response, error) {
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return nil, err
		}
		if uid, ok := body["uid"].(string); ok {
			*replaced = uid
		}
		body["uid"] = foreignReadbackUID
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		if cancel != nil {
			cancel()
		}
		return resp, nil
	}
}

// A final readback that names another object under the held ID is the
// identity error under every `on_create_timeout`, whether or not the run was
// interrupted once that answer arrived: ClusterCreate's RejectReadback for an
// admitted POST. Nothing marks the create unsettled for the next plan to wait
// on. With a durable create token the row is cleared, for the next apply to
// claim the cluster by that token. Without one the row keeps the ID and the
// UID the create answered, public and private, for Terraform to taint, and
// the error says how to keep it.
func TestInterruptedClusterFinalReadbackRejectsForeignUID(t *testing.T) {
	for _, durable := range []bool{false, true} {
		for _, keep := range []bool{false, true} {
			for _, interrupted := range []bool{true, false} {
				name := fmt.Sprintf("durable=%t keep=%t interrupted=%t", durable, keep, interrupted)
				t.Run(name, func(t *testing.T) { checkForeignClusterReadback(t, durable, keep, interrupted) })
			}
		}
	}
}

func checkForeignClusterReadback(t *testing.T, durable, keep, interrupted bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := context.CancelFunc(nil)
	if interrupted {
		stop = cancel
	}
	platform := hardwarePlatform(t, "cluster")
	var created string
	p := newFinalReadbackProvider(platform, withForeignUID(stop, &created))
	k := pendingKinds()["cluster"]
	config := k.plan(t, k.build(&Meta{}))
	if keep {
		config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	}
	advice := []string{"Terraform plans to replace a tainted resource.", replacementRisk(nameCluster), "terraform untaint"}
	if durable {
		config[createTokenAttribute] = str("durable-token")
		advice = []string{
			"state records no cluster.",
			"It claims a visible cluster carrying the configured create token.",
			"It refuses a visible cluster whose ownership it cannot prove.",
			"It sends a create if the platform reports no cluster.",
			"A `terraform destroy` before that apply finds no cluster in state.",
			"To remove the cluster, run that apply first, then destroy.",
			"With `adopt_only`, that apply records the cluster and sends nothing.",
		}
	}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, config, map[string]string{"create": "5s"}, p)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(ctx, null, run.plan(null, nil))
	if p.reads.Load() != 2 || (ctx.Err() != nil) != interrupted {
		t.Fatalf("expected the final read with interrupted=%t, got %d reads and context error %v: %s", interrupted, p.reads.Load(), ctx.Err(), protoDiagText(got.diags))
	}
	held := rejectedRow{id: platform.id, uid: created}
	if durable {
		held = rejectedRow{}
	}
	checkRejectedReadback(t, got, held, append([]string{"Could not confirm the cluster's identity", foreignReadbackUID}, advice...)...)
}

// rejectedRow is the row a rejected readback leaves: the created ID and UID,
// or none.
type rejectedRow struct{ id, uid string }

// checkRejectedReadback checks ClusterCreate's RejectedReadbackOwnership: one
// identity error that says each of says, no warning that keeps the row, and
// the row holding the created ID and UID, or no row when held is empty, with
// the create settled.
func checkRejectedReadback(t *testing.T, got applied, held rejectedRow, says ...string) {
	t.Helper()
	text := protoDiagText(got.diags)
	errs := diagnosticErrors(got.diags)
	said := len(errs) == 1
	for _, want := range says {
		said = said && strings.Contains(errs[0], want)
	}
	if !said ||
		strings.Contains(text, "final read was interrupted") || strings.Contains(text, "WARNING: Could not confirm") {
		t.Fatalf("want only the identity error saying %q:\n%s", says, text)
	}
	if held == (rejectedRow{}) {
		if !got.state.IsNull() {
			t.Fatalf("want the row cleared for the next apply's claim:\n%s", text)
		}
		return
	}
	if got.state.IsNull() {
		t.Fatalf("the row was cleared, want it held for Terraform to taint:\n%s", text)
	}
	if id := protoAttrs(t, got.state)["id"]; !id.Equal(str(held.id)) {
		t.Errorf("row ID = %v, want %q", id, held.id)
	}
	if uid, private := heldUIDOf(t, got), protocolPrivateUID(t, got.private); held.uid == "" || uid != held.uid || private != held.uid {
		t.Errorf("row UID = %q, private UID = %q, want the create's %q", uid, private, held.uid)
	}
	if r3Marker(t, got.private) {
		t.Error("the create was marked unsettled, want the identity error to settle it")
	}
}

// The instance group's final readback takes the same verdict: the pin refuses
// the other UID, and the identity error stands under either policy.
func TestInterruptedInstanceGroupFinalReadbackRejectsForeignUID(t *testing.T) {
	for _, tc := range []struct {
		name              string
		keep, interrupted bool
	}{
		{name: "default", interrupted: true},
		{name: "keep", keep: true, interrupted: true},
		{name: "default without interrupt"},
		{name: "keep without interrupt", keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop := context.CancelFunc(nil)
			if tc.interrupted {
				stop = cancel
			}
			platform := hardwarePlatform(t, "instance group")
			var created string
			p := newFinalReadbackProvider(platform, withForeignUID(stop, &created))
			k := pendingKinds()["instance group"]
			config := k.plan(t, k.build(&Meta{}))
			if tc.keep {
				config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
			}
			run := newProtocolRunWithProvider(t, "http://127.0.0.1", instanceGroupResourceSuffix, config, map[string]string{"create": "5s"}, p)
			null := tftypes.NewValue(run.obj, nil)
			got := run.apply(ctx, null, run.plan(null, nil))
			if p.reads.Load() != 2 || (ctx.Err() != nil) != tc.interrupted {
				t.Fatalf("expected the final read with interrupted=%t, got %d reads and context error %v: %s", tc.interrupted, p.reads.Load(), ctx.Err(), protoDiagText(got.diags))
			}
			checkRejectedReadback(t, got, rejectedRow{id: platform.id, uid: created}, "The object changed identity", foreignReadbackUID)
		})
	}
}
