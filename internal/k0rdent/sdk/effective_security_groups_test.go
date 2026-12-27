package sdk_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestEffectiveSecurityGroupIteratorRefusesIncompleteReports(t *testing.T) {
	const cluster = `"object":{"kind":"cluster","id":"cluster-a","uid":"00000000-0000-4000-8000-000000000001"}`
	const emptyBlock = `{"id":"vpc-a","securityGroups":[],"securityGroupRules":{"ingress":[],"egress":[]}}`
	for _, tt := range []struct {
		name string
		body string
		want string
	}{
		{"no object identity", `{"vpcs":[]}`, "object identity"},
		{"wrong cluster", `{"object":{"kind":"cluster","id":"cluster-b"},"vpcs":[]}`, "different object"},
		{"missing VPC list", `{` + cluster + `}`, "required array vpcs"},
		{"missing group list", `{` + cluster + `,"vpcs":[{"id":"vpc-a","securityGroupRules":{"ingress":[],"egress":[]}}]}`, "required array securityGroups"},
		{"second block has null ingress", `{` + cluster + `,"vpcs":[` + emptyBlock + `,{"id":"vpc-b","securityGroups":[],"securityGroupRules":{"ingress":null,"egress":[]}}]}`, "securityGroupRules.ingress"},
		{"missing egress", `{` + cluster + `,"vpcs":[{"id":"vpc-a","securityGroups":[],"securityGroupRules":{"ingress":[]}}]}`, "securityGroupRules.egress"},
		{"object has no VPCs", `{` + cluster + `,"vpcs":[]}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reads int
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				reads++
				if q := req.URL.Query(); q.Get("objectKind") != "cluster" || q.Get("objectId") != "cluster-a" {
					t.Fatalf("effective group query lost its scope: %s", req.URL)
				}
				reply := sdkJSONReply(http.StatusOK, tt.body)
				reply.Header.Set("X-Request-ID", "effective-report")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			params := &k0rdent.ListSecurityGroupsEffectiveParams{ObjectKind: "cluster", ObjectId: "cluster-a"}
			var failures []error
			var blocks int
			for _, err := range client.AllSecurityGroupsEffective(t.Context(), "test", "demo", params) {
				if err != nil {
					failures = append(failures, err)
					continue
				}
				blocks++
			}
			if reads != 1 || blocks != 0 {
				t.Fatalf("read %d times and returned %d blocks, errors = %v", reads, blocks, failures)
			}
			if tt.want == "" {
				if len(failures) != 0 {
					t.Fatalf("empty report returned errors: %v", failures)
				}
				return
			}
			var failure *k0rdent.APIError
			if len(failures) != 1 || !errors.As(failures[0], &failure) || failure.Operation != "listSecurityGroupsEffective" ||
				failure.StatusCode != http.StatusOK || failure.RequestID != "effective-report" || !strings.Contains(failure.Message, tt.want) {
				t.Fatalf("errors = %v, want a single typed error mentioning %q", failures, tt.want)
			}
		})
	}
}
