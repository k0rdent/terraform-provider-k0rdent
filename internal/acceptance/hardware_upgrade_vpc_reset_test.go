package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareUpgradeFallbackResetsOnlyItsOwnVPC(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, receiptScope, receiptKind, ownerUID string
		method                                          string
		allowed                                         bool
	}{
		{"cluster", "cluster", "demo", "clusters", sweptUID, http.MethodPost, true},
		{"instance group", "instance_group", "demo", "instance-groups", sweptUID, http.MethodPost, true},
		{"replaced owner", "cluster", "demo", "clusters", foreignUID, http.MethodPost, false},
		{"wrong scope", "cluster", "other", "clusters", sweptUID, http.MethodPost, false},
		{"wrong kind", "cluster", "demo", "instance-groups", sweptUID, http.MethodPost, false},
		{"missing owner", "cluster", "demo", "clusters", "", http.MethodPost, false},
		{"delete", "cluster", "demo", "clusters", sweptUID, http.MethodDelete, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const base = "/api"
			const path = base + "/v1/regions/east/projects/demo/networking/vpcs/owned-vpc"
			var writes atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET " + path:
					fmt.Fprintf(w, `{"id":"owned-vpc","uid":%q,"ownerKind":%q,"ownerId":%q,"securityGroups":["old-group"]}`, foreignUID, tc.kind, tc.ownerUID)
				case tc.method + " " + path:
					writes.Add(1)
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			at, err := url.Parse(upstream.URL + base)
			if err != nil {
				t.Fatal(err)
			}
			receipts := &walkthroughDestroyReceipts{byPath: map[string]realapi.SweepObject{}}
			collection := &url.URL{Path: base + "/v1/regions/east/projects/" + tc.receiptScope + "/compute/" + tc.receiptKind}
			receipts.remember(collection, realapi.SweepObject{ID: "run-owner", UID: sweptUID})
			recorder := newPipelineRecorderWithGuard(t, at.String(), func(req *http.Request) error {
				return receipts.check(req, at)
			})
			req, err := http.NewRequestWithContext(t.Context(), tc.method, recorder.endpoint+strings.TrimPrefix(path, base), strings.NewReader(`{"securityGroups":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := harnessHTTP.Do(req)
			if resp != nil {
				defer resp.Body.Close()
			}
			if tc.allowed && (err != nil || resp == nil || resp.StatusCode != http.StatusAccepted || writes.Load() != 1) {
				t.Fatalf("owned VPC reset sent %d writes, response %v, error %v", writes.Load(), resp, err)
			}
			if !tc.allowed && (err != nil || resp == nil || resp.StatusCode != http.StatusForbidden || writes.Load() != 0) {
				t.Fatalf("refused VPC operation sent %d writes, error %v", writes.Load(), err)
			}
		})
	}
}
