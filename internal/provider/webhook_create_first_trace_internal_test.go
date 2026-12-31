package provider

import (
	"context"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccWebhook_CreateFirstReceivesAnOrdinaryCreateRequest(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	fresh := traceWebhookCreate(t, cli, false)
	replaced := traceWebhookCreate(t, cli, true)
	if !reflect.DeepEqual(fresh, replaced) {
		t.Fatal("the replacement's apply carries information that distinguishes it from a fresh create")
	}
	t.Log("the create-first replacement and a fresh duplicate create send identical ApplyResourceChange requests")
}

func traceWebhookCreate(t *testing.T, cli string, replace bool) *tfprotov6.ApplyResourceChangeRequest {
	t.Helper()
	w := start(t, ownership.Webhook, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
	w.cli, w.createFirst = cli, replace
	const url = "https://hooks.example.test/already-there"
	w.p.must(http.MethodPost, w.kind.collection, map[string]any{"url": url, "event_types": w.config["event_types"]})
	w.set(map[string]any{"url": url})
	c := w.onTheCLI()
	requests := make(chan *tfprotov6.ApplyResourceChangeRequest, 1)
	c.wrap = func(server tfprotov6.ProviderServer) tfprotov6.ProviderServer {
		return webhookCreateTrace{ProviderServer: server, requests: requests}
	}
	w.p.forget()
	prior := w.row
	if !replace {
		prior = nil
	}
	done := c.apply(t.Context(), prior)
	if done.failed() || done.row == nil {
		t.Fatalf("the apply sent %q and reported %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	wantWrites := "create"
	if replace {
		wantWrites = "create, delete"
	}
	if w.sent() != wantWrites {
		t.Fatalf("replacement=%t sent %q, want %q", replace, w.sent(), wantWrites)
	}
	const warning = "already has this URL and event types"
	if !strings.Contains(strings.Join(done.planWarns, "\n"), warning) {
		t.Fatalf("replacement=%t did not warn about the matching subscription: %q", replace, done.planWarns)
	}
	t.Logf("replacement=%t writes=%q", replace, w.sent())
	select {
	case req := <-requests:
		return req
	default:
		t.Fatal("the CLI never called ApplyResourceChange to create the webhook")
		return nil
	}
}

type webhookCreateTrace struct {
	tfprotov6.ProviderServer
	requests chan<- *tfprotov6.ApplyResourceChangeRequest
}

func (s webhookCreateTrace) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	if req.TypeName == ResourceName(webhookSubscriptionResourceSuffix) && isNull(req.PriorState) && !isNull(req.PlannedState) {
		s.requests <- req
	}
	return s.ProviderServer.ApplyResourceChange(ctx, req)
}
