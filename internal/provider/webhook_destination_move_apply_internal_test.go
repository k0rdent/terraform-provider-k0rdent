package provider

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccWebhook_DestinationMovesInOneApply(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	for _, tc := range []struct {
		name       string
		before     []string
		after      []string
		count      bool
		dependsOnB bool
	}{
		{name: "swap", before: []string{moveWebhookA, moveWebhookB}, after: []string{moveWebhookB, moveWebhookA}},
		{name: "shift count", before: []string{moveWebhookA, moveWebhookB, moveWebhookC}, after: []string{moveWebhookB, moveWebhookC, moveWebhookA}, count: true},
		{name: "remove and move", before: []string{moveWebhookA, moveWebhookB}, after: []string{moveWebhookB}, dependsOnB: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := start(t, ownership.Webhook, ownership.NoRow, ownership.Absent, ownership.NoProof)
			w.cli = cli
			c := w.onTheCLI()
			configureWebhookMovesWithDependency(c, tc.before, tc.count, tc.dependsOnB)
			if errs, _, _ := c.run(t.Context(), "apply", "-auto-approve", "-parallelism=1"); len(errs) != 0 {
				t.Fatalf("initial apply returned %q", errs)
			}
			configureWebhookMoves(c, tc.after, tc.count)
			w.p.forget()
			if errs, _, _ := c.run(t.Context(), "plan", "-out=planned", "-parallelism=1"); len(errs) != 0 {
				t.Fatalf("plan returned %q", errs)
			}
			errs, _, _ := c.run(t.Context(), "apply", "-parallelism=1", "planned")
			t.Logf("writes=%q errors=%q", w.sent(), errs)
			if len(errs) != 0 {
				t.Fatalf("the move must finish in one apply: %q", errs)
			}
			checkActiveWebhookDestinations(t, w, tc.after)
			if writes := w.sent(); strings.Count(writes, "delete") != len(tc.before) || strings.Count(writes, "create") != len(tc.after) {
				t.Fatalf("apply sent %q, want %d deletes and %d creates", writes, len(tc.before), len(tc.after))
			}
			w.p.forget()
			errs, _, _ = c.run(t.Context(), "destroy", "-auto-approve", "-parallelism=1")
			if len(errs) != 0 || len(w.liveObjects()) != 0 || len(w.p.sent()) != len(tc.after) {
				t.Fatalf("destroy returned %q and sent %q", errs, w.sent())
			}
		})
	}
}

func checkActiveWebhookDestinations(t *testing.T, w *ownedWorld, urls []string) {
	t.Helper()
	var destinations []string
	for _, row := range w.liveObjects() {
		url, ok := row["url"].(string)
		if !ok || row["is_active"] != true {
			t.Fatalf("expected an active subscription with a URL: %v", row["id"])
		}
		destinations = append(destinations, url)
	}
	slices.Sort(destinations)
	if want := slices.Sorted(slices.Values(urls)); !slices.Equal(destinations, want) {
		t.Fatalf("active destinations are %q, want %q", destinations, want)
	}
}
