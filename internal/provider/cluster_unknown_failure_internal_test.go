package provider

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestUnknownFailureAdvice(t *testing.T) {
	t.Parallel()
	list := func(ids ...string) types.List {
		values := make([]attr.Value, 0, len(ids))
		for _, id := range ids {
			values = append(values, types.StringValue(id))
		}
		return types.ListValueMust(types.StringType, values)
	}
	for name, tc := range map[string]struct {
		configured bool
		held       types.List
		body       string // empty for no advice
	}{
		"groups held":                 {false, list("a", "b"), `{"securityGroups": ["a", "b"]}`},
		"groups configured and held":  {true, list("a"), `{"securityGroups": ["a"]}`},
		"groups taken off":            {true, list(), `{"securityGroups": []}`},
		"no groups":                   {false, list(), ""},
		"no groups and none reported": {false, types.ListNull(types.StringType), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := unknownFailureAdvice(clusterTarget{region: "r", project: "p"}, "c", tc.configured, tc.held)
			if (got == "") != (tc.body == "") || !strings.Contains(got, tc.body) {
				t.Errorf("the advice is %q, want %q in it", got, tc.body)
			}
		})
	}
}

// failedClusterClient answers every read with a failed cluster whose operation
// has the given stages. With another status than 200, the read fails.
func failedClusterClient(t *testing.T, status int, stages string) *k0rdent.ClientWithResponses {
	t.Helper()
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"id":"c","uid":"6f1f1c1e-0000-4000-8000-000000000001","state":"failed","operation":{"executionId":"x","status":"failed"` + stages + `}}`
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestStagesRuleOutAGroupChange checks that only an operation with stages, such
// as an upgrade, drops the group advice.
func TestStagesRuleOutAGroupChange(t *testing.T) {
	t.Parallel()
	const upgrade = `,"stages":[{"key":"rolling-workers","label":"Rolling workers","status":"failed"}]`
	for name, tc := range map[string]struct {
		status  int
		stages  string
		advised bool
	}{
		"an upgrade":     {http.StatusOK, upgrade, false},
		"a group change": {http.StatusOK, "", true},
		"empty stages":   {http.StatusOK, `,"stages":[]`, true},
		"a failed read":  {http.StatusNotFound, upgrade, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := heldCluster{failedClusterClient(t, tc.status, tc.stages), clusterTarget{region: "r", project: "p"}, "c", "6f1f1c1e-0000-4000-8000-000000000001"}
			if tc.status == http.StatusOK {
				if live := h.readFailed(t.Context()); live.Observation == nil {
					t.Fatalf("the read failed: %v", live.readErr)
				}
			}
			if got := h.ruleOutGroups(t.Context(), "advice"); (got != "") != tc.advised {
				t.Errorf("the advice is %q", got)
			}
		})
	}
}

// TestUnknownFailureAdviceLeavesOutTheOwnCreate checks that advice for a
// confirmed create failure omits the security group request. Sending it could
// make the platform report the failed cluster as `active`.
func TestUnknownFailureAdviceLeavesOutTheOwnCreate(t *testing.T) {
	t.Parallel()
	groups := types.ListValueMust(types.StringType, []attr.Value{types.StringValue("a")})
	for execution, advised := range map[string]bool{"own-create": false, "another-operation": true} {
		u := &clusterUpdate{
			h:        heldCluster{client: failedClusterClient(t, http.StatusOK, ""), target: clusterTarget{region: "r", project: "p"}, id: "c", uid: "u"},
			record:   createRecord{UID: "u", Execution: "own-create"},
			observed: clusterModel{SecurityGroups: groups},
			confirmation: clusterNow{found: true, uid: "u", state: k0rdent.ClusterStateFailed, execution: execution,
				status: k0rdent.OperationStatusFailed, completed: time.Unix(1, 0)},
		}
		if got := u.unknownFailureAdvice(t.Context()); (got != "") != advised {
			t.Errorf("a cluster that failed in %s gets %q", execution, got)
		}
	}
}
