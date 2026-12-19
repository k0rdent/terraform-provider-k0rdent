package provider

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/action"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A write is never sent to an object that changed after the provider checked
// it. A 429 is resent only after a new check, and a gateway's 401 isn't resent.
func TestARefusedPowerCycleIsNotSentToAChangedMachine(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := &powerAPI{}
			api.refuse = func(w http.ResponseWriter) {
				if len(api.sent) > 1 {
					writeTestJSON(t, w, http.StatusAccepted, map[string]any{"id": testPowerInstance})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = fmt.Fprint(w, `{"message":"Unauthorized"}`)
			}
			api.after = func(method string, row map[string]any) {
				if method == http.MethodPost {
					row["reservationUuid"] = "01234567-89ab-cdef-0123-456789abcdef"
					row["hostname"] = "srv-gpu-2"
				}
			}
			act := api.action(t)
			wire := testTransport(t)
			client, err := k0rdent.New(act.meta.Endpoint, k0rdent.WithCredential(k0rdent.NewAPIKeyCredential("key", nil)),
				k0rdent.WithTransport(noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/auth/token") {
						return mintGood(900)(req)
					}
					return wire.RoundTrip(req)
				}))))
			if err != nil {
				t.Fatal(err)
			}
			act.meta.Client = client
			resp := action.InvokeResponse{SendProgress: func(action.InvokeProgressEvent) {}}
			act.Invoke(t.Context(), action.InvokeRequest{Config: actionConfig(t, act, powerConfig("powerCycle"))}, &resp)
			if sent := api.seen(); len(sent) != 1 || !resp.Diagnostics.HasError() {
				t.Errorf("sent %q with diagnostics %v, want one powerCycle and an error", sent, resp.Diagnostics)
			}
		})
	}
}
