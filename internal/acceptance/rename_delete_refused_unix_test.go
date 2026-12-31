//go:build unix

package acceptance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccExplicitCreate_RecoversAfterARefusedShiftDelete(t *testing.T) {
	fakeOnly(t, "it orders a shifted list against the fake")
	t.Parallel()
	for _, k := range adoptingKinds()[1:] {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			x, y, z := "acc-refused-"+k.name+"-x", "acc-refused-"+k.name+"-y", "acc-refused-"+k.name+"-z"
			address := k.resource + ".test"
			replay := orderedDeleteReply(t, c, k, z, address+"[2]", address+"[0]", "", refuseDelete)
			writeAliased(c, countedIDs(k, "acceptance", true, x, y, z))
			c.must("apply", "-auto-approve")
			uidY := fakeUID(t, k.collection+"/"+y)
			uidZ := fakeUID(t, k.collection+"/"+z)
			k.fields += afterTheDelete + "  timeouts { create = \"5s\" }\n"
			writeAliased(c, countedIDs(k, "acceptance", true, y, z), newAddressWaits())

			out, code, _, _ := replay()
			if code != 1 {
				t.Fatalf("the shift exited %d, want the DELETE refusal:\n%s", code, out)
			}
			mustSay(t, "the failed shift", out, "delete refused")
			for addr, uid := range map[string]string{address + "[0]": uidY, address + "[1]": uidZ, address + "[2]": uidZ} {
				view := c.must("state", "show", addr)
				mustSay(t, addr, view, uid)
			}
			c.step("plan after the refused delete", 2, "", "plan", "-detailed-exitcode", "-out=shift.tfplan")
			c.must("apply", "shift.tfplan")
			c.must("plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
			for _, id := range []string{x, y, z} {
				if body := k.object(t, id); body != "" {
					t.Errorf("destroy left %s live: %s", id, body)
				}
			}
		})
	}
}

const rateLimitedCreate = "rate limited"

func TestAccExplicitCreate_ConfirmedDeleteRejectsLateUID(t *testing.T) {
	fakeOnly(t, "it replays stale reads after a confirmed deletion")
	t.Parallel()
	for _, tc := range []struct {
		kind  adoptingKind
		reply string
	}{
		{adoptingKinds()[1], "securityGroupId"},
		{adoptingKinds()[2], "clusterId"},
		{adoptingKinds()[2], rateLimitedCreate},
	} {
		t.Run(tc.kind.name+"/"+tc.reply, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			k := tc.kind
			id := "acc-late-deleted-" + k.name
			if tc.reply == rateLimitedCreate {
				id += "-retry"
			}
			replay := orderedDeleteReply(t, c, k, id, k.resource+".a", "", tc.reply, confirmDelete)
			first := k.block("a", id, "")
			c.destroyOnCleanup()
			writeAliased(c, first)
			c.must("apply", "-auto-approve")
			writeAliased(c, k.block("b", id, afterTheDelete+renamedField), newAddressWaits())

			out, code, posts, patches := replay()
			mustSay(t, "the failed rename", out, "this run also deletes it for another address")
			if code != 1 || posts != 1 || patches != 0 {
				t.Errorf("rename exited %d with %d POSTs and %d PATCHes, want one POST and no PATCH:\n%s", code, posts, patches, out)
			}
			if strings.Contains(out, " was created,") || strings.Contains(out, "carries on with it") {
				t.Errorf("the rename reported creation after rejecting the old UID:\n%s", out)
			}
			if rows := k.addresses(c); len(rows) != 0 {
				t.Errorf("state holds %v after deletion and a refused takeover", rows)
			}

			// The proxy simulated the delete. Take the fake's object back into
			// state so the cleanup can delete it.
			writeAliased(c, first)
			c.must("apply", "-auto-approve")
		})
	}
}

func TestAccExplicitCreate_UnconfirmedDeleteRefusesTakeover(t *testing.T) {
	fakeOnly(t, "it holds a delete poll until the operation times out")
	t.Parallel()
	for _, k := range adoptingKinds()[1:] {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			id := "acc-unconfirmed-delete-" + k.name
			oldAddr := k.resource + ".a"
			replay := orderedDeleteReply(t, c, k, id, oldAddr, "", "", leaveDeletePending)
			first := k.block("a", id, "  timeouts { delete = \"3s\" }\n")
			c.destroyOnCleanup()
			writeAliased(c, first)
			c.must("apply", "-auto-approve")
			object := k.collection + "/" + id
			uid := fakeUID(t, object)
			writeAliased(c, k.block("b", id, afterTheDelete+renamedField), newAddressWaits())

			out, code, posts, patches := replay()
			writeAliased(c, first)
			mustSay(t, "the failed rename", out, "still `deleting` at the last read", "this run also deletes it for another address")
			if code != 1 || posts != 0 || patches != 0 {
				t.Errorf("rename exited %d with %d POSTs and %d PATCHes, want no writes from create:\n%s", code, posts, patches, out)
			}
			if rows := k.addresses(c); len(rows) != 1 || rows[0] != oldAddr {
				t.Errorf("state holds %v, want only %s", rows, oldAddr)
			}
			if got := c.holds(oldAddr, object); got != uid {
				t.Errorf("%s holds %q, want UID %q", oldAddr, got, uid)
			}
		})
	}
}

type deleteReplay int

const (
	refuseDelete deleteReplay = iota
	confirmDelete
	leaveDeletePending
)

// orderedDeleteReply holds the DELETE until the new address looks up the old
// UID and any preceding replacement has saved its row.
func orderedDeleteReply(t *testing.T, c *cliRun, k adoptingKind, id, oldAddr, firstAddr, createReply string, result deleteReplay) func() (string, int, int32, int32) {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	object := k.collection + "/" + id
	deleteEnded, firstSaved, firstGet := make(chan struct{}), make(chan struct{}), make(chan struct{})
	order := claimDeleteOrder{t: t}
	retry := createReply == rateLimitedCreate
	namedTimeout := createReply != "" && !retry
	if firstAddr == "" {
		close(firstSaved)
	}
	var active, deleting atomic.Bool
	var gets, posts, patches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case active.Load() && r.Method == http.MethodDelete && r.URL.Path == object:
			deleting.Store(true)
			order.tell(c.dir, deleteStarted)
			order.await(firstGet, "the create did not look up the object during the DELETE")
			order.await(firstSaved, "the first replacement did not finish")
			if result == refuseDelete {
				http.Error(w, `{"message":"delete refused"}`, http.StatusForbidden)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case deleting.Load() && r.Method == http.MethodGet && r.URL.Path == object:
			// Core replans the resource before calling Create. Hold the
			// first lookup in Create, after the plan's lookup.
			n := gets.Add(1)
			if n == 2 {
				close(firstGet)
				if result != leaveDeletePending {
					order.await(deleteEnded, "the old address did not finish its DELETE")
				}
			}
			switch {
			case firstAddr != "" && n >= 3:
				select {
				case <-r.Context().Done():
				case <-time.After(1300 * time.Millisecond):
				}
			case result == leaveDeletePending && n == 3:
				_, body, err := readFake(object)
				var row map[string]any
				if err != nil || json.Unmarshal(body, &row) != nil {
					t.Errorf("couldn't read the object for the delete poll: %s (%v)", body, err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				row["state"] = "deleting"
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(row); err != nil {
					t.Error(err)
				}
				return
			case result == leaveDeletePending && n == 4:
				select {
				case <-r.Context().Done():
				case <-time.After(6 * time.Second):
					t.Error("the delete poll didn't stop at its timeout")
				}
				return
			case result == confirmDelete && (n == 3 || n == 4 || namedTimeout && n == 5 && posts.Load() == 1):
				// The delete poll confirms absence. The next read checks
				// the free name before POST. A named 504 gets one more 404.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				if _, err := w.Write([]byte(`{"error":{"code":404,"reason":"NOT_FOUND","message":"not found"}}`)); err != nil {
					t.Error(err)
				}
				return
			case retry && n == 6:
				// The resend check saw the original UID. The recovery read
				// now returns another UID with the same token.
				_, body, err := readFake(object)
				var row map[string]any
				if err != nil || json.Unmarshal(body, &row) != nil {
					t.Errorf("couldn't read the cluster for the recovery reply: %s (%v)", body, err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				row["uid"] = "11111111-2222-4333-8444-555555555555"
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(row); err != nil {
					t.Error(err)
				}
				return
			}
			proxy.ServeHTTP(w, r)
		case active.Load() && retry && r.Method == http.MethodPost && r.URL.Path == k.collection:
			posts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			if _, err := w.Write([]byte(`{"error":{"code":429,"reason":"RESOURCE_EXHAUSTED","message":"rate limited"}}`)); err != nil {
				t.Error(err)
			}
		case active.Load() && namedTimeout && r.Method == http.MethodPost && r.URL.Path == k.collection:
			posts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGatewayTimeout)
			if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": 504, "message": "deadline exceeded", "reason": "DEADLINE_EXCEEDED",
				"details": []any{map[string]any{"metadata": map[string]string{createReply: id}}},
			}}); err != nil {
				t.Error(err)
			}
		default:
			if active.Load() && r.Method == http.MethodPatch && r.URL.Path == object {
				patches.Add(1)
			}
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	c.addEnv(provider.EnvVar("ENDPOINT"), server.URL)
	return func() (string, int, int32, int32) {
		stream := &applyStream{ended: map[string]chan struct{}{oldAddr + " delete": deleteEnded}}
		if firstAddr != "" {
			stream.ended[firstAddr+" create"] = firstSaved
		}
		cmd := c.command("apply", "-json", "-auto-approve")
		cmd.Stdout, cmd.Stderr = stream, stream
		active.Store(true)
		if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		active.Store(false)
		deleting.Store(false)
		if _, err := os.Stat(filepath.Join(c.dir, deleteStarted)); err != nil {
			t.Errorf("the DELETE didn't reach the proxy: %v", err)
		}
		return stream.text.String(), cmd.ProcessState.ExitCode(), posts.Load(), patches.Load()
	}
}
