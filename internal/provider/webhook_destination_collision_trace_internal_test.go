package provider

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A delete-first replacement can lose its old subscription before the provider
// sees an apply-time destination. Exercise both destinations to show why a
// refusal after resolving the URL is too late, even though an ordinary
// replacement with an apply-time URL works.
func TestAccWebhook_DestinationCollisionTrace(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	const match = "https://hooks.example.test/already-there"
	const free = "https://hooks.example.test/free"
	for _, tc := range []struct {
		name, url string
		matches   int
	}{
		{"collision known at apply", match, 2},
		{"free URL known at apply", free, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := start(t, ownership.Webhook, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
			w.cli = cli
			w.p.must(http.MethodPost, w.kind.collection, map[string]any{
				"url": match, "event_types": w.config["event_types"],
			})
			w.set(map[string]any{"url": later{tc.url}})
			c := w.onTheCLI()
			w.p.forget()
			var mu sync.Mutex
			var lists []string
			w.p.gate = func(path string) {
				if path == w.kind.collection {
					mu.Lock()
					lists = append(lists, w.sent())
					mu.Unlock()
				}
			}
			done := c.apply(t.Context(), w.row)
			w.p.openGate()
			mu.Lock()
			reads := slices.Clone(lists)
			mu.Unlock()
			checkWebhookDestinationTrace(t, w, done, reads, tc.url, tc.matches)
		})
	}
}

func checkWebhookDestinationTrace(t *testing.T, w *ownedWorld, done coreRun, reads []string, url string, want int) {
	t.Helper()
	const warning = "A webhook subscription already has this URL and event types"
	planned := strings.Contains(strings.Join(done.planWarns, "\n"), warning)
	applied := strings.Contains(strings.Join(done.applyWarn, "\n"), warning)
	t.Logf("action=%s writes=%q list reads after writes=%q collision warning at plan=%t at apply=%t",
		done.action, w.sent(), reads, planned, applied)
	if done.failed() || w.sent() != "delete, create" || !slices.Contains(reads, "delete") {
		t.Fatalf("apply sent %q with reads %q and errors %q %q", w.sent(), reads, done.planErrs, done.applyErrs)
	}
	if planned || applied != (want == 2) {
		t.Fatalf("unexpected collision warning: plan %q, apply %q", done.planWarns, done.applyWarn)
	}
	matches := 0
	for _, row := range w.liveObjects() {
		if row["url"] == url && row["is_active"] == true {
			matches++
		}
	}
	t.Logf("active subscriptions at destination=%d", matches)
	if matches != want {
		t.Fatalf("matched %d active subscriptions, want %d", matches, want)
	}
}
