package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestSDKSecurityGroupRenameSendsOnlyDisplayName(t *testing.T) {
	const displayName = "New display name"
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var fields map[string]string
		if err := json.NewDecoder(req.Body).Decode(&fields); err != nil {
			t.Fatal(err)
		}
		if req.Method != http.MethodPatch || len(fields) != 1 || fields["displayName"] != displayName {
			t.Fatalf("rename sent %s with %v", req.Method, fields)
		}
		return sdkJSONReply(http.StatusOK, `{"id":"sample","displayName":"New display name","rules":{"ingress":[],"egress":[]}}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	var update sdk.SecurityGroupUpdateRequest
	update.DisplayName = new(displayName)
	group, err := client.UpdateSecurityGroup(t.Context(), "us-texas-1", "demo", "sample", update)
	if err != nil || group.DisplayName == nil || *group.DisplayName != displayName {
		t.Fatalf("rename returned %+v, %v", group, err)
	}
}

func TestSDKSecurityGroupUpdateRetainsAnInterruptedResponseError(t *testing.T) {
	requests := 0
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodPatch {
			t.Errorf("method = %q, want PATCH", req.Method)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"interrupted-update"}},
			Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
		}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}

	group, err := client.UpdateSecurityGroup(t.Context(), "us-texas-1", "demo", "sample", sdk.SecurityGroupUpdateRequest{})
	var failure *k0rdent.APIError
	if requests != 1 || group.Id != "" || !errors.Is(err, io.ErrUnexpectedEOF) ||
		!errors.As(err, &failure) || failure.Operation != "updateSecurityGroup" ||
		failure.StatusCode != http.StatusOK || failure.RequestID != "interrupted-update" {
		t.Fatalf("update made %d requests and returned %+v, %v", requests, group, err)
	}
}

func TestSDKSecurityGroupResponseIdentity(t *testing.T) {
	const region, project, id = "us-texas-1", "demo", "sample"
	for _, tc := range []struct {
		name, method, operation, body string
		status                        int
		serverAssigned, wantError     bool
	}{
		{"read another group", http.MethodGet, "getSecurityGroup", `{"id":"other","state":"active","rules":{"ingress":[],"egress":[]}}`, http.StatusOK, false, true},
		{"update another group", http.MethodPatch, "updateSecurityGroup", `{"id":"other","rules":{"ingress":[],"egress":[]}}`, http.StatusOK, false, true},
		{"create another group", http.MethodPost, "createSecurityGroup", `{"id":"other","rules":{"ingress":[],"egress":[]}}`, http.StatusCreated, false, true},
		{"read group in another project", http.MethodGet, "getSecurityGroup", `{"id":"sample","state":"active","selfLink":"/v1/regions/us-texas-1/projects/other/networking/security-groups/sample","rules":{"ingress":[],"egress":[]}}`, http.StatusOK, false, true},
		{"update group in another region", http.MethodPatch, "updateSecurityGroup", `{"id":"sample","selfLink":"/v1/regions/us-west-1/projects/demo/networking/security-groups/sample","rules":{"ingress":[],"egress":[]}}`, http.StatusOK, false, true},
		{"create with inconsistent assigned ID", http.MethodPost, "createSecurityGroup", `{"id":"assigned","selfLink":"/v1/regions/us-texas-1/projects/demo/networking/security-groups/other","rules":{"ingress":[],"egress":[]}}`, http.StatusCreated, true, true},
		{"read group with a matching self link", http.MethodGet, "getSecurityGroup", `{"id":"sample","state":"active","selfLink":"https://example.test/api/v1/regions/us-texas-1/projects/demo/networking/security-groups/sample","rules":{"ingress":[],"egress":[]}}`, http.StatusOK, false, false},
		{"server assigns the ID", http.MethodPost, "createSecurityGroup", `{"id":"assigned","rules":{"ingress":[],"egress":[]}}`, http.StatusCreated, true, false},
		{"legacy read without an ID", http.MethodGet, "getSecurityGroup", `{"state":"active","rules":{"ingress":[],"egress":[]}}`, http.StatusOK, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != tc.method {
					t.Errorf("method = %q, want %q", req.Method, tc.method)
				}
				reply := sdkJSONReply(tc.status, tc.body)
				reply.Header.Set("X-Request-Id", "group-response")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var group sdk.SecurityGroup
			switch tc.method {
			case http.MethodGet:
				group, err = client.GetSecurityGroup(t.Context(), region, project, id)
			case http.MethodPatch:
				group, err = client.UpdateSecurityGroup(t.Context(), region, project, id, sdk.SecurityGroupUpdateRequest{})
			case http.MethodPost:
				var request sdk.SecurityGroupCreateRequest
				if !tc.serverAssigned {
					request.Id = new(id)
				}
				group, err = client.CreateSecurityGroup(t.Context(), region, project, request)
			}
			if calls != 1 {
				t.Errorf("sent %d requests, want one", calls)
			}
			if tc.wantError {
				var failure *k0rdent.APIError
				if group.Id != "" || group.State != nil || !errors.As(err, &failure) || failure.Operation != tc.operation ||
					failure.RequestID != "group-response" || failure.StatusCode != tc.status {
					t.Fatalf("mismatched response yielded %+v, %v", group, err)
				}
				return
			}
			if err != nil || (tc.serverAssigned && group.Id != "assigned") ||
				(tc.method == http.MethodGet && (group.State == nil || *group.State != k0rdent.SecurityGroupStateActive)) {
				t.Fatalf("valid response yielded %+v, %v", group, err)
			}
		})
	}
}

func TestSDKSecurityGroupRequiresRuleLists(t *testing.T) {
	const region, project, id = "us-texas-1", "demo", "sample"
	for _, tc := range []struct {
		name, method, operation, body, missing string
		status                                 int
	}{
		{"missing rules on read", http.MethodGet, "getSecurityGroup", `{"id":"sample"}`, "rules.ingress", http.StatusOK},
		{"null ingress on create", http.MethodPost, "createSecurityGroup", `{"id":"sample","rules":{"ingress":null,"egress":[]}}`, "rules.ingress", http.StatusCreated},
		{"missing egress on update", http.MethodPatch, "updateSecurityGroup", `{"id":"sample","rules":{"ingress":[]}}`, "rules.egress", http.StatusOK},
		{"empty lists are valid", http.MethodGet, "getSecurityGroup", `{"id":"sample","rules":{"ingress":[],"egress":[]}}`, "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != tc.method {
					t.Errorf("method = %q, want %q", req.Method, tc.method)
				}
				reply := sdkJSONReply(tc.status, tc.body)
				reply.Header.Set("X-Request-Id", "group-rules")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var group sdk.SecurityGroup
			switch tc.method {
			case http.MethodGet:
				group, err = client.GetSecurityGroup(t.Context(), region, project, id)
			case http.MethodPost:
				group, err = client.CreateSecurityGroup(t.Context(), region, project, sdk.SecurityGroupCreateRequest{})
			case http.MethodPatch:
				group, err = client.UpdateSecurityGroup(t.Context(), region, project, id, sdk.SecurityGroupUpdateRequest{})
			}
			if tc.missing == "" {
				if err != nil || group.Rules.Ingress == nil || group.Rules.Egress == nil {
					t.Fatalf("explicit empty rules yielded %+v, %v", group, err)
				}
				return
			}
			var failure *k0rdent.APIError
			if group.Id != "" || !errors.As(err, &failure) || failure.Operation != tc.operation ||
				failure.RequestID != "group-rules" || failure.StatusCode != tc.status || !strings.Contains(failure.Message, tc.missing) {
				t.Fatalf("incomplete rules yielded %+v, %v", group, err)
			}
		})
	}
}

func TestSDKSecurityGroupListRejectsUnusablePages(t *testing.T) {
	for _, tc := range []struct {
		name, body, message string
		params              *k0rdent.ListSecurityGroupsParams
	}{
		{"missing collection", `{}`, "required array securityGroups", nil},
		{"null collection", `{"securityGroups":null}`, "required array securityGroups", nil},
		{"cursor on offset page", `{"securityGroups":[],"nextPageToken":"more"}`, "continuation cursor",
			&k0rdent.ListSecurityGroupsParams{Offset: new(int32(0))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				answer := sdkJSONReply(http.StatusOK, tc.body)
				answer.Header.Set("X-Request-Id", "group-page")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListSecurityGroups(t.Context(), "us-texas-1", "demo", tc.params)
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "listSecurityGroups" || failure.StatusCode != http.StatusOK ||
				failure.RequestID != "group-page" || !strings.Contains(failure.Message, tc.message) ||
				page.SecurityGroups != nil || page.NextPageToken != nil {
				t.Fatalf("page = %+v, error = %v", page, err)
			}
		})
	}
}

func TestSecurityGroupCatalogSelectsTenantGroupsAcrossPages(t *testing.T) {
	const emptyRules = `"rules":{"ingress":[],"egress":[]}`
	var offsets []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		if query.Get("limit") != "2" || query.Get("state") != "active" {
			t.Fatalf("catalog request = %s", req.URL.RawQuery)
		}
		offset := query.Get("offset")
		offsets = append(offsets, offset)
		switch offset {
		case "0":
			return sdkJSONReply(http.StatusOK, `{"totalCount":3,"securityGroups":[{"id":"z",`+emptyRules+`},{"id":"b","ownerKind":"vpc",`+emptyRules+`}]}`), nil
		case "2":
			return sdkJSONReply(http.StatusOK, `{"totalCount":3,"securityGroups":[{"id":"a",`+emptyRules+`}]}`), nil
		default:
			t.Fatalf("unexpected catalog offset %q", offset)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	read := securitygroup.CatalogReader(func(ctx context.Context, params *k0rdent.ListSecurityGroupsParams) (securitygroup.Page, error) {
		return client.ListSecurityGroups(ctx, "us-texas-1", "demo", params)
	})
	groups, stable, err := read.All(t.Context(), k0rdent.ListSecurityGroupsParams{State: new(k0rdent.ListSecurityGroupsParamsStateActive)}, 2, 2, 1)
	if err != nil || !stable || !slices.Equal(offsets, []string{"0", "2"}) {
		t.Fatalf("catalog stable = %t, offsets = %v, error = %v", stable, offsets, err)
	}
	if len(groups) != 3 || groups[0].Id != "z" || groups[1].Id != "b" || groups[2].Id != "a" {
		t.Fatalf("unfiltered catalog = %+v", groups)
	}
	groups = securitygroup.SelectByID(groups, true)
	if len(groups) != 2 || groups[0].Id != "a" || groups[1].Id != "z" {
		t.Fatalf("tenant catalog = %+v", groups)
	}
}

func TestSDKSecurityGroupIteratorRejectsIncompletePage(t *testing.T) {
	const complete = `{"id":"first","rules":{"ingress":[],"egress":[]}}`
	const incomplete = `{"id":"incomplete","rules":{"ingress":[],"egress":null}}`
	var calls int
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		cursor := req.URL.Query().Get("pageToken")
		switch calls {
		case 1:
			if cursor != "start" {
				t.Errorf("first cursor = %q, want start", cursor)
			}
			return sdkJSONReply(http.StatusOK, `{"securityGroups":[`+complete+`],"nextPageToken":"next"}`), nil
		case 2:
			if cursor != "next" {
				t.Errorf("second cursor = %q, want next", cursor)
			}
			reply := sdkJSONReply(http.StatusOK, `{"securityGroups":[`+complete+`,`+incomplete+`],"nextPageToken":"unreachable"}`)
			reply.Header.Set("X-Request-Id", "bad-group-page")
			return reply, nil
		default:
			t.Fatalf("requested another page after the incomplete reply: %s", req.URL)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var failures []error
	for group, err := range client.AllSecurityGroups(t.Context(), "us-texas-1", "demo", &k0rdent.ListSecurityGroupsParams{PageToken: new("start")}) {
		if err != nil {
			failures = append(failures, err)
			continue
		}
		ids = append(ids, group.Id)
	}
	if !slices.Equal(ids, []string{"first"}) || len(failures) != 1 || calls != 2 {
		t.Fatalf("iterator yielded %v and %v after %d requests", ids, failures, calls)
	}
	var failure *k0rdent.APIError
	if !errors.As(failures[0], &failure) || failure.StatusCode != http.StatusOK || failure.Operation != "listSecurityGroups" ||
		failure.RequestID != "bad-group-page" || !strings.Contains(failure.Message, "rules.egress") {
		t.Fatalf("unexpected page error %v", failures[0])
	}
}

func TestSDKSecurityGroupRulesMatchEquivalentPortSpellingsInOrder(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithTransport(spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	permit := k0rdent.SecurityGroupRule{
		Action: "permit", Protocol: "tcp", SourcePrefix: "192.0.2.0/24",
		DestinationPrefix: "198.51.100.0/24", DestinationPortRange: new("80-80"),
	}
	deny := permit
	deny.Action = "deny"
	rules := sdk.SecurityGroupRules{Ingress: []k0rdent.SecurityGroupRule{permit, deny}}
	request := sdk.SecurityGroupCreateRequest{Rules: &rules}
	request.Id = new("sdk-normalized-rules")
	group, err := client.CreateSecurityGroup(t.Context(), "us-texas-1", "demo", request)
	if err != nil || len(group.Rules.Ingress) != 2 {
		t.Fatalf("create returned %+v, %v", group, err)
	}
	if !group.IsTenantOwned() || group.IsVPCDefault() {
		t.Fatal("a tenant-created group was reported as platform-managed")
	}
	observedPort := group.Rules.Ingress[0].DestinationPortRange
	if observedPort == nil || *observedPort != "80" || !rules.Equal(group.Rules) ||
		!group.Rules.Equal(rules) || *rules.Ingress[0].DestinationPortRange != "80-80" {
		t.Fatal("comparison lost the reported or requested port spelling")
	}
	if rules.Equal(sdk.SecurityGroupRules{Ingress: []k0rdent.SecurityGroupRule{deny, permit}}) {
		t.Fatal("reordering first-match rules compared equal")
	}
	ipv6 := permit
	ipv6.SourcePrefix = "2001:db8::/32"
	spelled := ipv6
	// The API treats an empty name as absent and returns a canonical prefix.
	spelled.Name, spelled.SourcePrefix, spelled.DestinationPortRange = new(""), "2001:DB8:0::/32", new("0080")
	if !(sdk.SecurityGroupRules{Ingress: []k0rdent.SecurityGroupRule{ipv6}}).Equal(
		sdk.SecurityGroupRules{Ingress: []k0rdent.SecurityGroupRule{spelled}}) {
		t.Fatal("two spellings of one rule compared different")
	}
	for _, tc := range []struct {
		name   string
		change func(*k0rdent.SecurityGroupRule)
	}{
		{"omitted port", func(r *k0rdent.SecurityGroupRule) { r.DestinationPortRange = nil }},
		{"different range", func(r *k0rdent.SecurityGroupRule) { r.DestinationPortRange = new("80-81") }},
		{"name", func(r *k0rdent.SecurityGroupRule) { r.Name = new("ssh") }},
		{"different prefix", func(r *k0rdent.SecurityGroupRule) { r.SourcePrefix = "192.0.2.0/25" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := sdk.SecurityGroupRules{Ingress: slices.Clone(group.Rules.Ingress)}
			tc.change(&changed.Ingress[0])
			if rules.Equal(changed) {
				t.Fatalf("changed rule compared equal: %+v", changed.Ingress[0])
			}
		})
	}
}

func TestSDKEffectiveSecurityGroupsAgainstTheFakeContract(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithTransport(spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	const region, project = "us-texas-1", "demo"
	const clusterID, vpcID = "sdk-effective", "vpc-sdk-effective"
	const ownerID, floorID = "owner-group", "floor-group"
	ctx := t.Context()
	rule := k0rdent.SecurityGroupRule{Action: "permit", Protocol: "tcp", SourcePrefix: "192.0.2.0/24",
		DestinationPrefix: "198.51.100.0/24", DestinationPortRange: new("443"), Name: new("service")}
	deny := rule
	deny.Action, deny.Name = "deny", nil
	createGroup := func(id string, rules sdk.SecurityGroupRules) sdk.SecurityGroup {
		t.Helper()
		request := sdk.SecurityGroupCreateRequest{Rules: &rules}
		request.Id = new(id)
		group, err := client.CreateSecurityGroup(ctx, region, project, request)
		if err != nil || group.Uid == nil {
			t.Fatalf("create group %s: %v", id, err)
		}
		return group
	}
	owner := createGroup(ownerID, sdk.SecurityGroupRules{Ingress: []k0rdent.SecurityGroupRule{deny, rule}})
	floor := createGroup(floorID, sdk.SecurityGroupRules{Ingress: []k0rdent.SecurityGroupRule{rule}, Egress: []k0rdent.SecurityGroupRule{rule}})

	request := sdk.NewClusterCreateRequest("/v1/regions/us-texas-1/compute/cluster-types/gpu-single")
	request.Id, request.SecurityGroups = new(clusterID), new([]string{ownerID})
	cluster, err := client.CreateCluster(ctx, region, project, request)
	if err != nil || cluster.Uid == nil {
		t.Fatalf("create cluster: %v", err)
	}
	floorBinding := []string{floorID, ownerID}
	bound, err := client.SetVPCSecurityGroups(ctx, region, project, vpcID, k0rdent.VPCSecurityGroupsRequest{SecurityGroups: floorBinding})
	if err != nil || bound.Uid == nil || !slices.Equal(bound.SecurityGroups, floorBinding) {
		t.Fatalf("bind groups: %+v, %v", bound, err)
	}
	assertGroups := func(t *testing.T, page sdk.EffectiveSecurityGroups, ids, sources []string) sdk.EffectiveSecurityGroupsVPC {
		t.Helper()
		if len(page.Vpcs) != 1 || page.Vpcs[0].Id != vpcID || len(page.Vpcs[0].SecurityGroups) != len(ids) {
			t.Fatalf("effective groups: %+v", page.Vpcs)
		}
		block := page.Vpcs[0]
		for i, group := range block.SecurityGroups {
			if group.Id != ids[i] || string(group.Source) != sources[i] || group.RuleCount != 2 {
				t.Errorf("group %d = %+v, want %s from %s with two rules", i, group, ids[i], sources[i])
			}
		}
		return block
	}

	t.Run("owner order and rules", func(t *testing.T) {
		page, err := client.ListSecurityGroupsEffective(t.Context(), region, project,
			&k0rdent.ListSecurityGroupsEffectiveParams{ObjectKind: "cluster", ObjectId: clusterID})
		if err != nil {
			t.Fatal(err)
		}
		block := assertGroups(t, page, []string{ownerID, floorID}, []string{"cluster", "vpc"})
		if page.Object.Uid != *cluster.Uid || block.SecurityGroups[0].Uid != *owner.Uid || block.SecurityGroups[0].SourceId != clusterID ||
			block.SecurityGroups[1].Uid != *floor.Uid || block.SecurityGroups[1].SourceId != vpcID {
			t.Errorf("object or group identity differs from the source: %+v, %+v", page.Object, block.SecurityGroups)
		}
		ingress, egress := block.SecurityGroupRules.Ingress, block.SecurityGroupRules.Egress
		if len(ingress) != 3 || ingress[0].SecurityGroupId != ownerID || ingress[0].Action != "deny" ||
			ingress[1].SecurityGroupId != ownerID || ingress[1].Action != "permit" ||
			ingress[1].Name == nil || *ingress[1].Name != "service" ||
			ingress[1].DestinationPortRange == nil || *ingress[1].DestinationPortRange != "443" ||
			ingress[2].SecurityGroupId != floorID || len(egress) != 1 || egress[0].SecurityGroupId != floorID {
			t.Errorf("unexpected rule order or fields: %+v", block.SecurityGroupRules)
		}
	})
	t.Run("VPC binding order", func(t *testing.T) {
		page, err := client.ListSecurityGroupsEffective(t.Context(), region, project,
			&k0rdent.ListSecurityGroupsEffectiveParams{ObjectKind: "vpc", ObjectId: vpcID})
		if err != nil {
			t.Fatal(err)
		}
		block := assertGroups(t, page, floorBinding, []string{"vpc", "vpc"})
		if page.Object.Uid != *bound.Uid || block.SecurityGroups[0].SourceId != vpcID || block.SecurityGroups[1].SourceId != vpcID {
			t.Errorf("VPC query returned the wrong object or source: %+v, %+v", page.Object, block.SecurityGroups)
		}
	})
	t.Run("missing in project", func(t *testing.T) {
		page, err := client.ListSecurityGroupsEffective(t.Context(), region, "example",
			&k0rdent.ListSecurityGroupsEffectiveParams{ObjectKind: "vpc", ObjectId: vpcID})
		if !errors.Is(err, k0rdent.ErrNotFound) || len(page.Vpcs) != 0 {
			t.Fatalf("missing VPC returned %+v, %v", page, err)
		}
	})
}

func TestSecurityGroupRuleCountStaysWide(t *testing.T) {
	const group = `{"id":"sample","ruleCount":4294967297,"rules":{"ingress":[],"egress":[]}}`
	const groups = "/v1/regions/us-texas-1/projects/demo/networking/security-groups"
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		body := group
		if req.URL.Path == groups {
			body = `{"securityGroups":[` + group + `],"totalCount":1}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.GetSecurityGroup(t.Context(), "us-texas-1", "demo", "sample")
	if err != nil || got.RuleCount == nil || *got.RuleCount != 4294967297 {
		t.Fatalf("get returned %+v, %v", got, err)
	}
	page, err := client.ListSecurityGroups(t.Context(), "us-texas-1", "demo", nil)
	if err != nil || len(page.SecurityGroups) != 1 || page.SecurityGroups[0].RuleCount == nil || *page.SecurityGroups[0].RuleCount != 4294967297 {
		t.Fatalf("list returned %+v, %v", page, err)
	}
}

func TestSDKSecurityGroupDeleteRequiresNoContent(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodDelete {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				reply := sdkJSONReply(status, "")
				reply.Header.Set("X-Request-Id", "security-group-delete")
				return reply, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			err = client.DeleteSecurityGroup(t.Context(), "region", "project", "sample")
			if status == http.StatusNoContent {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "deleteSecurityGroup" || failure.StatusCode != status ||
				failure.RequestID != "security-group-delete" {
				t.Fatalf("unexpected delete response: %v", err)
			}
		})
	}
}

func TestSDKSecurityGroupAttachmentsRequireAnArray(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{name: "missing", body: `{}`},
		{name: "null", body: `{"attachments":null}`},
		{name: "empty", body: `{"attachments":[]}`, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("X-Read-Label") != "attachment-check" {
					t.Fatal("the attachment read omitted its request editor")
				}
				return sdkJSONReply(http.StatusOK, tc.body), nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			label := func(_ context.Context, req *http.Request) error {
				req.Header.Set("X-Read-Label", "attachment-check")
				return nil
			}
			got, err := client.ListSecurityGroupAttachments(t.Context(), "us-texas-1", "demo", "sample", label)
			if tc.valid {
				if err != nil || got.Attachments == nil || len(got.Attachments) != 0 {
					t.Fatalf("empty attachment list returned %+v, %v", got, err)
				}
				return
			}
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || got.Attachments != nil {
				t.Fatalf("unreadable attachment list returned %+v, %v", got, err)
			}
		})
	}
}
