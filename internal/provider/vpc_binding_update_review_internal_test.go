package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

func TestVPCBindingSavedPlanKeepsGroupsAttachedBeforeApply(t *testing.T) {
	const original = "g1"
	live := []string{original, "outside"}
	var posts int
	api := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method == http.MethodPost {
			posts++
			var body struct {
				SecurityGroups []string `json:"securityGroups"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			live = body.SecurityGroups
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
		}
		writeJSON(w, reviewBindingVPC(live))
		return w.Result(), nil
	})

	r := reviewBindingResource(t, api)
	// The saved plan still has the group list observed before the other writer ran.
	req := reviewBindingUpdate(t, r, []string{original}, []string{"g2"})
	resp := resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), req, &resp)
	if posts != 0 || !slices.Equal(live, []string{original, "outside"}) {
		t.Fatalf("sent %d POSTs, groups = %v, want no POST and [g1 outside]", posts, live)
	}
	if !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(req.State.Raw) {
		t.Fatalf("want a refusal that keeps the prior state, got %v and %v", resp.Diagnostics, resp.State.Raw)
	}

	containsAll(t, "the refusal", diagText(resp.Diagnostics),
		"The VPC's security groups differ from the last read", "No update was sent")
	// A fresh plan can acknowledge the current list and then update it.
	req = reviewBindingUpdate(t, r, live, []string{"g2", "outside"})
	resp = resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), req, &resp)
	if resp.Diagnostics.HasError() || posts != 1 || !slices.Equal(live, []string{"g2", "outside"}) {
		t.Fatalf("fresh plan sent %d POSTs and left %v, diagnostics %v", posts, live, resp.Diagnostics)
	}
}

func TestVPCBindingUnconfirmedUpdateReportsTheEarlierPost(t *testing.T) {
	for _, status := range []int{0, http.StatusBadGateway, http.StatusGatewayTimeout, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			checkVPCBindingUnconfirmedUpdate(t, status)
		})
	}
}

func checkVPCBindingUnconfirmedUpdate(t *testing.T, status int) {
	t.Helper()
	var posts, readsAfterPost int
	api := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodPost:
			posts++
			if status == 0 {
				return nil, errors.New("connection dropped after sending the update")
			}
			writeTestError(t, w, status, "the update got no success answer")
		case posts == 0:
			writeJSON(w, reviewBindingVPC([]string{"g1"}))
		default:
			readsAfterPost++
			if status == http.StatusTooManyRequests && readsAfterPost == 1 {
				// The transport sees changed groups before a retry. Recovery's
				// next read can't establish which write changed them.
				writeJSON(w, reviewBindingVPC([]string{"g2"}))
			} else {
				writeTestError(t, w, http.StatusNotFound, "could not read the updated VPC")
			}
		}
		return w.Result(), nil
	})
	r := reviewBindingResource(t, api)
	req := reviewBindingUpdate(t, r, []string{"g1"}, []string{"g2"})
	resp := resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), req, &resp)

	wantReads := 1
	if status == http.StatusTooManyRequests {
		wantReads = 2
	}
	if posts != 1 || readsAfterPost != wantReads || !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(req.State.Raw) {
		t.Fatalf("got %d POSTs, %d later GETs, diagnostics %v, state %v", posts, readsAfterPost, resp.Diagnostics, resp.State.Raw)
	}
	got := diagText(resp.Diagnostics)
	if strings.Contains(got, "No update was sent") {
		t.Errorf("diagnostic treated a possible earlier write as a pre-write change: %s", got)
	}
	if status == http.StatusTooManyRequests {
		containsAll(t, "the refusal", got, "security groups changed before the update could be retried", "already sent an update", "stopped before sending another update")
	}
}

func reviewBindingVPC(groups []string) map[string]any {
	return map[string]any{"id": "v1", "uid": identityHeld, "state": settledState, "securityGroups": groups}
}

func reviewBindingResource(t *testing.T, api http.RoundTripper) *vpcSecurityGroupsResource {
	t.Helper()
	return withMeta(&vpcSecurityGroupsResource{}, resendMetaWithTransport(t, "https://vpc.test", noWaitRetry(api)))
}

func reviewBindingUpdate(t *testing.T, r *vpcSecurityGroupsResource, live, next []string) resource.UpdateRequest {
	t.Helper()
	prior, schema := testValue(t, r, bindingValues("v1", live...))
	planned, _ := testValue(t, r, bindingValues("v1", next...))
	req := resource.UpdateRequest{
		State: tfsdk.State{Raw: prior, Schema: schema.Schema},
		Plan:  tfsdk.Plan{Raw: planned, Schema: schema.Schema},
	}
	freshPrivate(t, &req.Private, nil)
	if ds := recordUID(t.Context(), req.Private, identityHeld); ds.HasError() {
		t.Fatal(ds)
	}
	return req
}

func TestVPCBindingRefusedPostReportsChangedGroupsBeforeRetry(t *testing.T) {
	t.Parallel()
	var posts, readsAfterPost int
	live := []string{"g1"}
	api := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method == http.MethodPost {
			posts++
			live = []string{"g1", "outside"}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"error": map[string]any{
				"code": http.StatusConflict, "message": "another operation is rendering",
				"reason": conflictInUse, "requestId": "test",
			}})
		} else {
			row := reviewBindingVPC(live)
			if posts > 0 {
				readsAfterPost++
				if readsAfterPost == 1 {
					row["state"] = "updating"
				}
			}
			writeJSON(w, row)
		}
		return w.Result(), nil
	})
	r := reviewBindingResource(t, api)
	req := reviewBindingUpdate(t, r, []string{"g1"}, []string{"g2"})
	resp := resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), req, &resp)
	if posts != 1 || !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(req.State.Raw) {
		t.Fatalf("want one refused POST and the old row, got %d POSTs, %v and %v", posts, resp.Diagnostics, resp.State.Raw)
	}
	got := diagText(resp.Diagnostics)
	containsAll(t, "the refusal", got, "stopped before sending another update", "include any you want to keep")
	if strings.Contains(got, "could not confirm the result") {
		t.Fatalf("a refused POST was reported as unconfirmed: %s", got)
	}
}
