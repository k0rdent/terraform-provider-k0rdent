package provider

import (
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccWebhook_KnownDestinationCollisionTrace(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	for _, tc := range []struct {
		name         string
		eventsOnly   bool
		matchAtApply bool
	}{
		{name: "delete first"},
		{name: "events only", eventsOnly: true},
		{name: "matching subscription appears after the plan", matchAtApply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := start(t, ownership.Webhook, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
			w.cli = cli
			url, events := w.config["url"], w.config["event_types"]
			if tc.eventsOnly {
				events = []any{"io.k0rdent.cluster.failed.v1"}
			} else {
				url = "https://hooks.example.test/already-there"
			}
			addMatch := func() {
				w.p.must(http.MethodPost, w.kind.collection, map[string]any{"url": url, "event_types": events})
			}
			if tc.matchAtApply {
				w.between = addMatch
			} else {
				addMatch()
			}
			w.set(map[string]any{"url": url, "event_types": events})
			checkWebhookKnownCollision(t, w, url, events, !tc.matchAtApply)
		})
	}
	t.Run("same URL with different events", func(t *testing.T) {
		w := start(t, ownership.Webhook, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
		w.cli = cli
		current := w.config["url"]
		const url = "https://hooks.example.test/another-filter"
		other := w.p.must(http.MethodPost, w.kind.collection, map[string]any{
			"url": url, "event_types": []string{"io.k0rdent.cluster.failed.v1"},
		})
		w.set(map[string]any{"url": url})
		w.p.forget()
		c := w.onTheCLI()
		c.save(w.row)
		errs, warns, action := c.run(t.Context(), "plan")
		if len(errs) != 0 || action != coreReplace {
			t.Fatalf("collision planned %q, errors %q", action, errs)
		}
		id, ok := other["id"].(string)
		if !ok || id == "" {
			t.Fatal("the matching subscription has no ID")
		}
		warning := strings.Join(warns, "\n")
		containsAll(t, "destination warning", warning,
			"A webhook subscription already has this URL", id, "choose a different URL")
		if strings.Contains(warning, "receive each matching event twice") {
			t.Fatalf("the plan warns of duplicate delivery for disjoint event filters: %q", warns)
		}
		w.set(map[string]any{"url": current})
		c.configure()
		errs, warns, action = c.run(t.Context(), "plan")
		if len(errs) != 0 || len(warns) != 0 || action != coreNoOp || w.sent() != "" {
			t.Fatalf("keeping the original URL planned %q, errors %q, warnings %q, writes %q", action, errs, warns, w.sent())
		}
	})

	t.Run("match disappears after the plan", func(t *testing.T) {
		w := start(t, ownership.Webhook, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
		w.cli = cli
		const url = "https://hooks.example.test/already-there"
		other := w.p.must(http.MethodPost, w.kind.collection, map[string]any{"url": url, "event_types": w.config["event_types"]})
		id, ok := other["id"].(string)
		if !ok || id == "" {
			t.Fatal("the matching subscription has no ID")
		}
		w.set(map[string]any{"url": url})
		w.between = func() { w.p.must(http.MethodDelete, w.kind.collection+"/"+id, nil) }
		w.p.forget()
		done := w.onTheCLI().apply(t.Context(), w.row)
		if done.failed() || done.row == nil || w.sent() != "delete, create" {
			t.Fatalf("apply after the destination cleared sent %q and returned %q %q", w.sent(), done.planErrs, done.applyErrs)
		}
		if live := w.liveObjects(); len(live) != 1 || live[0]["id"] != w.boundTo(done.row) || live[0]["url"] != url {
			t.Fatal("the replacement must be the only subscription after the match disappears")
		}
	})
}

func checkWebhookKnownCollision(t *testing.T, w *ownedWorld, url, events any, targeted bool) {
	t.Helper()
	c := w.onTheCLI()
	w.p.forget()
	done := c.apply(t.Context(), w.row)
	if done.failed() || done.action != coreReplace || w.sent() != "delete, create" {
		t.Fatalf("action=%q writes=%q plan errors=%q warnings=%q apply errors=%q",
			done.action, w.sent(), done.planErrs, done.planWarns, done.applyErrs)
	}
	const warning = "already has this URL and event types"
	planWarnings := strings.Join(done.planWarns, "\n")
	if targeted {
		containsAll(t, "the replacement plan", planWarnings, warning, "If the other subscription stays, this URL can receive each matching event twice")
	} else if strings.Contains(planWarnings, warning) {
		t.Fatalf("the plan warned about a subscription that appeared after planning: %q", done.planWarns)
	}
	containsAll(t, "the apply warning", strings.Join(done.applyWarn, "\n"), warning)
	live := w.liveObjects()
	if done.row == nil || done.deposed != nil || w.boundTo(done.row) == w.uid || len(live) != 2 {
		t.Fatal("expected a replacement in state and two live subscriptions")
	}
	for _, row := range live {
		if row["is_active"] != true || row["url"] != url || !reflect.DeepEqual(row["event_types"], events) {
			t.Fatalf("subscription %v did not match the active destination", row["id"])
		}
	}
	t.Logf("writes=%q active matches=%d, with a warning during apply", w.sent(), len(live))
	destroyWebhookAfterCollision(t, c, w.boundTo(done.row), targeted)
}

func destroyWebhookAfterCollision(t *testing.T, c terraformCLI, replacedID string, targeted bool) {
	t.Helper()
	w := c.w
	w.p.forget()
	args := []string{"destroy", "-auto-approve"}
	if targeted {
		args = append(args, "-target="+ResourceName(w.kind.suffix)+".it")
	}
	destroyErrs, _, _ := c.run(t.Context(), args...)
	if row, _ := c.rows(); len(destroyErrs) != 0 || row != nil || w.sent() != "delete" {
		t.Fatalf("destroy sent %q and returned %q", w.sent(), destroyErrs)
	}
	if remaining := w.liveObjects(); len(remaining) != 1 || remaining[0]["id"] == replacedID {
		t.Fatal("destroy must leave only the other subscription")
	}
}
