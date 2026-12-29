package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func handoffContext(ctx context.Context, meta *Meta) context.Context {
	ctx = withPermit(ctx, func(context.Context) error { return nil })
	return withHandoff(ctx, meta, derivedIDScope{clusterTarget{}, networkResourceSuffix}, "shared")
}

func TestWritesTakeTurnsWithoutASharedStore(t *testing.T) {
	t.Parallel()
	for name, meta := range map[string]*Meta{
		"embedded":   {derivedIDs: &derivedCreateIDs{}},
		"unopenable": {derivedIDs: &derivedCreateIDs{run: func() (*createrun.Run, error) { return nil, errors.New("read-only directory") }}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := handoffContext(t.Context(), meta)
			write := func(context.Context) (bool, error) { return true, nil }
			sent, err := managedWrite(ctx, func(outer context.Context) (bool, error) {
				short, cancel := context.WithTimeout(outer, 50*time.Millisecond)
				defer cancel()
				if waited, waitErr := managedWrite(short, write); waited || !errors.Is(waitErr, errHandoffWait) || !errors.Is(waitErr, context.DeadlineExceeded) {
					t.Errorf("a second write = (%t, %v), want it unsent at its deadline", waited, waitErr)
				}
				return true, nil
			})
			if err != nil || !sent {
				t.Fatalf("write = (%t, %v), want it sent", sent, err)
			}
			if sent, err = managedWrite(ctx, write); err != nil || !sent {
				t.Fatalf("the next write = (%t, %v), want it sent", sent, err)
			}
		})
	}
}

func TestADeleteStoppedBeforeItsTurnReportsWhatItSent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refusals, lost int
		want           deleteStart
		says           string
	}{
		"nothing sent":           {want: deleteFailed, says: "This destroy sent no delete"},
		"an earlier refusal":     {refusals: 1, want: deleteRefused, says: "refusal-1"},
		"an earlier lost answer": {refusals: 1, lost: 1, want: deleteFailed, says: "502 Bad Gateway"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			meta := &Meta{derivedIDs: &derivedCreateIDs{}}
			release, err := takeHandoff(handoffContext(t.Context(), meta))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			k := deletingWidgets()
			k.busy = []string{"updating"}
			busy, active := widgetIn("updating"), widgetIn("active")
			target := k.deleteTarget(deleteIdentity{}, reads(&busy, &active, &busy, &active))
			sends := 0
			send := func(ctx context.Context) (*http.Response, []byte, error) {
				if sends == tc.refusals {
					_, waitErr := takeHandoff(handoffContext(ctx, meta))
					return nil, nil, waitErr
				}
				sends++
				if tc.lost > 0 {
					noteDeleteAnswer(ctx, httptest.NewRequest(http.MethodDelete, "http://x/widget", nil), answer(http.StatusBadGateway, "", ""), nil)
				}
				body := strings.ReplaceAll(conflictV14(conflictInUse), "req-1", "refusal-1")
				return answer(http.StatusConflict, "", body), []byte(body), nil
			}
			var diags diag.Diagnostics
			got := k.runDelete(quickWait, "delete the widget", target, &diags).start(ctx, deleteRequest{path: "/widget", send: send})
			text := diagText(diags)
			if got != tc.want || sends != tc.refusals || !strings.Contains(text, tc.says) {
				t.Fatalf("delete = %d after %d sent, want %d saying %q:\n%s", got, sends, tc.want, tc.says, text)
			}
			if tc.refusals > 0 && strings.Contains(text, "sent no delete") {
				t.Errorf("the error denies a delete that was sent:\n%s", text)
			}
		})
	}
}

func TestAClusterDeleteStoppedBeforeItsTurnReportsWhatItSent(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]bool{"nothing sent": false, "an earlier lost answer": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			meta := &Meta{derivedIDs: &derivedCreateIDs{}}
			release, err := takeHandoff(handoffContext(t.Context(), meta))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, cancel := context.WithTimeout(watchDeleteAnswers(t.Context(), "/c"), 50*time.Millisecond)
			defer cancel()
			want, not := "The cluster stays in state", "The request did not complete"
			if lost {
				noteDeleteAnswer(ctx, httptest.NewRequest(http.MethodDelete, "http://x/c", nil), answer(http.StatusBadGateway, "", ""), nil)
				want, not = "502 Bad Gateway", "The cluster stays in state"
			}
			var diags diag.Diagnostics
			d := &clusterDelete{r: withMeta(&clusterResource{}, meta), diags: &diags}
			if next := d.send(handoffContext(ctx, meta)); next != deleteNextStop {
				t.Fatalf("a delete that never got its turn = %d, want it to stop", next)
			}
			if text := diagText(diags); !strings.Contains(text, want) || !strings.Contains(text, "this request wasn't sent") || strings.Contains(text, not) {
				t.Errorf("want %q and that the request wasn't sent:\n%s", want, text)
			}
		})
	}
}

// State written before the provider recorded create tokens can't rule out a
// claim, so its delete has to take turns too.
func TestStateWithoutARecordedTokenIsClaimable(t *testing.T) {
	t.Parallel()
	target := clusterTarget{region: "r", project: "p"}
	private := func(proof *tagProof) privateState {
		held := memPrivate{}
		if proof != nil {
			if diags := tagsKey.set(t.Context(), held, *proof); diags.HasError() {
				t.Fatal(diags)
			}
		}
		return held
	}
	none, token := proofFor("", ""), proofFor("token", "")
	for name, tc := range map[string]struct {
		proof *tagProof
		want  bool
	}{"not recorded": {nil, true}, "no token": {&none, false}, "a token": {&token, true}} {
		scoped := scopedPin(t.Context(), private(tc.proof), target, scopedFields{id: "n", uid: "u"})
		cluster := clusterPin(t.Context(), private(tc.proof), heldCluster{target: target, id: "c", uid: "u"}, clusterModel{})
		if scoped.claimable() != tc.want || cluster.claimable() != tc.want {
			t.Errorf("%s: claimable = %t and %t for a cluster, want %t", name, scoped.claimable(), cluster.claimable(), tc.want)
		}
	}
}

// A lost DELETE answer is matched by path, so the client has to send to the
// spelling that the match uses.
func TestDeletesAreSentToTheWatchedPath(t *testing.T) {
	t.Parallel()
	sent := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			sent <- r.URL.EscapedPath()
		}
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"access_token":"t","token_type":"Bearer","expires_in":3600}`); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	for _, suffix := range []string{"", "/", "//", "/Base", "/Base/", "/Base//", "/a%2Fb/"} {
		meta, err := newMeta(Settings{Endpoint: server.URL + suffix,
			Credential: CredentialSource{Kind: APIKeyCredential, APIKey: "k"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		watched, err := deleteRequestPath(k0rdent.NewDeleteNetworkRequest(deleteRequestOrigin(meta.Endpoint), "r", "p", "n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := meta.Client.DeleteNetworkWithResponse(t.Context(), "r", "p", "n"); err != nil {
			t.Fatal(err)
		}
		if got := <-sent; got != watched {
			t.Errorf("endpoint path %q sent the delete to %s, but its lost answers are matched on %s", suffix, got, watched)
		}
	}
}

func TestEndpointSpellingsShareReservations(t *testing.T) {
	t.Parallel()
	for spelling, want := range map[string]string{
		"https://api.example.test/":           "https://api.example.test",
		"https://API.example.test:443":        "https://api.example.test",
		"http://localhost:80/":                "http://localhost",
		"https://api.example.test:8443/Base/": "https://api.example.test:8443/Base",
	} {
		if got := canonicalEndpoint(spelling); got != want {
			t.Errorf("canonicalEndpoint(%q) = %q, want %q", spelling, got, want)
		}
	}
}
