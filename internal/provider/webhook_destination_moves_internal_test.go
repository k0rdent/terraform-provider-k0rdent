package provider

import (
	"context"
	"maps"
	"os"
	"reflect"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const (
	moveWebhookA               = "https://hooks.example.test/a"
	moveWebhookB               = "https://hooks.example.test/b"
	moveWebhookC               = "https://hooks.example.test/c"
	webhookTraceStoppedSummary = "The webhook trace stopped before sending a write"
)

// Core starts a new provider for a saved apply. The first delete can get the
// same request and API answers whether the other subscription moves or stays.
func TestAccWebhook_SwapAndCollisionSendTheSameFirstDelete(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	w := start(t, ownership.Webhook, ownership.NoRow, ownership.Absent, ownership.NoProof)
	w.cli = cli
	c := w.onTheCLI()
	configureWebhookMoves(c, []string{moveWebhookA, moveWebhookB}, false)
	if errs, _, _ := c.run(t.Context(), "apply", "-auto-approve", "-parallelism=1"); len(errs) != 0 {
		t.Fatalf("initial apply returned %q", errs)
	}
	initial := w.liveObjects()
	w.p.forget()
	swap := traceWebhookDelete(t, c, []string{moveWebhookB, moveWebhookA})
	stationary := []string{moveWebhookB, moveWebhookB}
	if webhookRPCURL(t, c, swap.PriorState) == moveWebhookB {
		stationary = []string{moveWebhookA, moveWebhookA}
	}
	collision := traceWebhookDelete(t, c, stationary)
	if !reflect.DeepEqual(swap, collision) {
		t.Fatal("the first delete RPC differs between the swap and the collision")
	}
	if !reflect.DeepEqual(initial, w.liveObjects()) || w.sent() != "" {
		t.Fatalf("the two applies changed the same platform snapshot with %q", w.sent())
	}
	t.Log("the first delete receives identical ApplyResourceChange requests for a swap and for a collision while the API lists the same two webhooks")
}

func traceWebhookDelete(t *testing.T, c terraformCLI, urls []string) *tfprotov6.ApplyResourceChangeRequest {
	t.Helper()
	configureWebhookMoves(c, urls, false)
	if errs, _, _ := c.run(t.Context(), "plan", "-out=planned", "-parallelism=1"); len(errs) != 0 {
		t.Fatalf("plan returned %q", errs)
	}
	calls := make(chan webhookMoveRPC, 1)
	c.wrap = func(server tfprotov6.ProviderServer) tfprotov6.ProviderServer {
		return webhookMoveTrace{ProviderServer: server, calls: calls}
	}
	errs, _, _ := c.run(t.Context(), "apply", "-parallelism=1", "planned")
	if len(errs) == 0 || errs[0] != webhookTraceStoppedSummary+": " {
		t.Fatalf("expected the trace to stop apply, got %q", errs)
	}
	select {
	case first := <-calls:
		if first.delete == nil {
			t.Fatalf("the first resource RPC during saved apply was %s", first.name)
		}
		t.Logf("destinations=%q first resource RPC=%s prior URL=%s planned private bytes=%d writes=%q",
			urls, first.name, webhookRPCURL(t, c, first.delete.PriorState), len(first.delete.PlannedPrivate), c.w.sent())
		return first.delete
	default:
		t.Fatal("saved apply sent no resource RPCs")
		return nil
	}
}

func webhookRPCURL(t *testing.T, c terraformCLI, raw *tfprotov6.DynamicValue) string {
	t.Helper()
	value, err := raw.Unmarshal(c.schema().ValueType())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]tftypes.Value
	var url string
	if err := value.As(&fields); err != nil {
		t.Fatal(err)
	}
	if err := fields["url"].As(&url); err != nil {
		t.Fatal(err)
	}
	return url
}

type webhookMoveRPC struct {
	name   string
	delete *tfprotov6.ApplyResourceChangeRequest
}

type webhookMoveTrace struct {
	tfprotov6.ProviderServer
	calls chan<- webhookMoveRPC
}

func (s webhookMoveTrace) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	s.record(webhookMoveRPC{name: "PlanResourceChange"})
	return s.ProviderServer.PlanResourceChange(ctx, req)
}

func (s webhookMoveTrace) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	s.record(webhookMoveRPC{name: "ReadResource"})
	return s.ProviderServer.ReadResource(ctx, req)
}

func (s webhookMoveTrace) ApplyResourceChange(_ context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	call := webhookMoveRPC{name: "ApplyResourceChange"}
	if isNull(req.PlannedState) && !isNull(req.PriorState) {
		call.name = "ApplyResourceChange(delete)"
		call.delete = req
	}
	s.record(call)
	// Leave the platform and prior state alone so the next plan starts from
	// the same snapshot.
	return &tfprotov6.ApplyResourceChangeResponse{
		NewState: req.PriorState, Private: req.PlannedPrivate, NewIdentity: req.PlannedIdentity,
		Diagnostics: []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: webhookTraceStoppedSummary}},
	}, nil
}

func (s webhookMoveTrace) record(call webhookMoveRPC) {
	select {
	case s.calls <- call:
	default:
	}
}

func configureWebhookMoves(c terraformCLI, urls []string, count bool) {
	configureWebhookMovesWithDependency(c, urls, count, false)
}

func configureWebhookMovesWithDependency(c terraformCLI, urls []string, count, dependsOnOther bool) {
	resources := make(map[string]any)
	if count {
		row := maps.Clone(c.w.config)
		row["count"], row["url"] = len(urls), "${local.destinations[count.index]}"
		resources["it"] = row
	} else {
		for i, url := range urls {
			row := maps.Clone(c.w.config)
			row["url"] = url
			if i == 0 && dependsOnOther {
				// The old dependency orders the replacement's delete before the removal.
				row["depends_on"] = []string{ResourceName(c.w.kind.suffix) + ".other"}
			}
			resources[[]string{"it", "other"}[i]] = row
		}
	}
	c.write("main.tf.json", map[string]any{
		"terraform": map[string]any{"required_providers": map[string]any{ProviderTypeName: map[string]any{"source": providerSource}}},
		"provider":  map[string]any{ProviderTypeName: map[string]any{"endpoint": c.w.p.url, "region": "test", "project": "test"}},
		"locals":    map[string]any{"destinations": urls},
		"resource":  map[string]any{ResourceName(c.w.kind.suffix): resources},
	})
}
