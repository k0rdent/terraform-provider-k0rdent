package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestClientExposesEachContractOperationWithContext(t *testing.T) {
	client := reflect.TypeFor[*sdk.Client]()
	for method := range client.Methods() {
		if method.Type.NumIn() < 2 || method.Type.In(1) != reflect.TypeFor[context.Context]() {
			t.Errorf("%s has no context as its first parameter", method.Name)
		}
	}
	for id := range k0rdent.Operations {
		name := strings.ToUpper(id[:1]) + id[1:]
		if id == "listClusterSshAccess" {
			name = "ListClusterSSHAccess"
		}
		if _, ok := client.MethodByName(name); !ok {
			t.Errorf("%s has no SDK operation", id)
		}
		if suffix, list := strings.CutPrefix(name, "List"); list {
			if _, ok := client.MethodByName("All" + suffix); !ok {
				t.Errorf("%s has no SDK iterator", id)
			}
		}
	}
}

func TestAllClusterTypeVersionsPreservesUnpagedRequests(t *testing.T) {
	for _, test := range []struct {
		name      string
		params    *k0rdent.ListClusterTypeVersionsParams
		query     string
		reply     string
		want      []int32
		wantError string
	}{
		{
			name:  "whole history",
			reply: `{"versions":[{"version":1},{"version":2},{"version":3}]}`,
			want:  []int32{1, 2, 3},
		},
		{
			name:   "filtered history",
			params: &k0rdent.ListClusterTypeVersionsParams{Status: new(k0rdent.ClusterTypeVersionStatusAvailable)},
			query:  "status=available",
			reply:  `{"versions":[{"version":2},{"version":3}]}`,
			want:   []int32{2, 3},
		},
		{
			name:      "different status in filtered history",
			params:    &k0rdent.ListClusterTypeVersionsParams{Status: new(k0rdent.ClusterTypeVersionStatusAvailable)},
			query:     "status=available",
			reply:     `{"versions":[{"version":2,"status":"available"},{"version":3,"status":"draft"}]}`,
			wantError: "different lifecycle status",
		},
		{
			name:      "repeated version UUID",
			reply:     `{"versions":[{"version":2,"versionId":"00000000-0000-4000-8000-000000000001"},{"version":3,"versionId":"00000000-0000-4000-8000-000000000001"}]}`,
			wantError: "repeated cluster type version ID",
		},
		{
			name:      "repeated version number",
			reply:     `{"versions":[{"version":2},{"version":2}]}`,
			wantError: "repeated cluster type version number",
		},
		{
			name:      "unexpected offset page",
			reply:     `{"versions":[{"version":1}],"offset":0,"limit":1,"totalCount":3}`,
			wantError: "offset paging metadata",
		},
		{
			name:      "absent version list",
			reply:     `{}`,
			wantError: "missing required array versions",
		},
		{
			name:  "explicit empty history",
			reply: `{"versions":[]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.RawQuery != test.query || !strings.HasSuffix(req.URL.Path, "/cluster-types/gpu-training/versions") {
					t.Fatalf("version history requested %s, want the versions path with query %q", req.URL, test.query)
				}
				reply := sdkJSONReply(http.StatusOK, test.reply)
				reply.Header.Set("X-Request-Id", "version-history-request")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var got []int32
			var failures []error
			for version, err := range client.AllClusterTypeVersions(t.Context(), "us-texas-1", "gpu-training", test.params) {
				if err != nil {
					failures = append(failures, err)
					continue
				}
				if version.Version == nil {
					t.Fatalf("version history yielded a version with no number: %+v", version)
				}
				got = append(got, *version.Version)
			}
			if calls != 1 || !slices.Equal(got, test.want) {
				t.Fatalf("%d requests yielded %v, want one request and %v", calls, got, test.want)
			}
			if test.wantError != "" {
				if len(failures) != 1 || !strings.Contains(failures[0].Error(), test.wantError) {
					t.Fatalf("history returned errors %v, want %q", failures, test.wantError)
				}
				var apiErr *k0rdent.APIError
				if !errors.As(failures[0], &apiErr) || apiErr.Operation != "listClusterTypeVersions" ||
					apiErr.StatusCode != http.StatusOK || apiErr.RequestID != "version-history-request" {
					t.Fatalf("history lost the response metadata: %v", failures[0])
				}
			} else if len(failures) != 0 {
				t.Fatalf("unpaged history returned errors %v", failures)
			}
		})
	}
}

func TestCredentialedClientCanMintThenCallTheFake(t *testing.T) {
	const lifetime = 4294967297
	server, err := fake.New(fake.Options{TokenLifetime: lifetime * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	transport := spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(transport),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	grant, err := sdk.NewClientCredentialsGrant(id, secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := client.MintToken(t.Context(), grant)
	if err != nil || token.AccessToken == "" {
		t.Fatalf("explicit mint failed: %v", err)
	}
	if token.ExpiresIn != lifetime {
		t.Fatalf("fake mint lifetime = %d, want %d", token.ExpiresIn, int64(lifetime))
	}
	request := sdk.NewClusterCreateRequest("/v1/regions/us-texas-1/compute/cluster-types/cpu-general")
	request.Id = new("typed-sdk")
	cluster, err := client.CreateCluster(t.Context(), "us-texas-1", "demo", request)
	if err != nil || cluster.Id != "typed-sdk" {
		t.Fatalf("create returned %q, %v", cluster.Id, err)
	}
	_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "not-created", nil)
	var apiError *k0rdent.APIError
	if !errors.As(err, &apiError) || apiError.StatusCode != http.StatusNotFound || !errors.Is(err, k0rdent.ErrNotFound) {
		t.Fatalf("missing cluster returned %v", err)
	}

	params := &k0rdent.ListClusterTypeVersionsParams{Limit: new(k0rdent.Limit(1)), Status: new(k0rdent.ClusterTypeVersionStatusAvailable)}
	var versions []int32
	for version, err := range client.AllClusterTypeVersions(t.Context(), "us-texas-1", "gpu-training", params) {
		if err != nil || version.Version == nil {
			t.Fatalf("version history yielded %+v, %v", version, err)
		}
		versions = append(versions, *version.Version)
	}
	if !slices.Equal(versions, []int32{2, 3}) {
		t.Fatalf("available cluster type versions = %v, want [2 3]", versions)
	}

	const region, project = "us-texas-1", "demo"
	pools, err := client.ListAddressPools(t.Context(), region, &k0rdent.ListAddressPoolsParams{Limit: new(k0rdent.Limit(3))})
	if err != nil || len(pools.AddressPools) != 3 || pools.AddressPools[0].IpVersion != k0rdent.AddressPoolIpVersionIPV4 {
		t.Fatalf("address pool catalog returned %+v, %v", pools, err)
	}
	types, err := client.ListClusterTypes(t.Context(), region, &k0rdent.ListClusterTypesParams{
		Offset: new(k0rdent.Offset(0)), IncludeDeprecated: new(true),
	})
	if err != nil || len(types.ClusterTypes) == 0 || types.ClusterTypes[0].Uid == nil || types.ClusterTypes[0].VersionId == nil {
		t.Fatalf("cluster type catalog returned %+v, %v", types, err)
	}
	vpcs, err := client.ListVPCs(t.Context(), region, project, nil)
	if err != nil || len(vpcs.Vpcs) == 0 || vpcs.Vpcs[0].Region == nil || *vpcs.Vpcs[0].Region != region ||
		vpcs.Vpcs[0].ProjectId == nil || *vpcs.Vpcs[0].ProjectId != project {
		t.Fatalf("VPC list returned %+v, %v", vpcs, err)
	}
}

func TestSDKCatalogReadsAgainstTheFakeContract(t *testing.T) {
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
	const org, project, region = "org-demo", "demo", "us-texas-1"
	for _, check := range []struct {
		name string
		read func(context.Context) (bool, error)
	}{
		{"regions", func(ctx context.Context) (bool, error) {
			page, err := client.ListRegions(ctx)
			return len(page.Regions) != 0, err
		}},
		{"address pool in another region", func(ctx context.Context) (bool, error) {
			pool, err := client.GetAddressPool(ctx, "eu-west-1", "tenant")
			return pool.SelfLink != nil && *pool.SelfLink == "/v1/regions/eu-west-1/networking/address-pools/tenant", err
		}},
		{"address pool catalog in another region", func(ctx context.Context) (bool, error) {
			page, err := client.ListAddressPools(ctx, "eu-west-1", &k0rdent.ListAddressPoolsParams{Limit: new(k0rdent.Limit(1))})
			return len(page.AddressPools) == 1, err
		}},
		{"organizations", func(ctx context.Context) (bool, error) {
			page, err := client.ListOrganizations(ctx, &k0rdent.ListOrganizationsParams{Offset: new(k0rdent.Offset(0))})
			return page.Organizations != nil && len(*page.Organizations) != 0, err
		}},
		{"organization detail", func(ctx context.Context) (bool, error) {
			value, err := client.GetOrganization(ctx, org)
			return value.Id != nil && *value.Id == org && value.ProjectSummary != nil, err
		}},
		{"roles", func(ctx context.Context) (bool, error) {
			page, err := client.ListRoles(ctx, org, nil)
			return page.Roles != nil && len(*page.Roles) != 0, err
		}},
		{"projects", func(ctx context.Context) (bool, error) {
			page, err := client.ListProjects(ctx, nil)
			return page.Projects != nil && len(*page.Projects) != 0, err
		}},
		{"project detail", func(ctx context.Context) (bool, error) {
			value, err := client.GetProjectInOrg(ctx, org, project)
			return value.Id != nil && *value.Id == project, err
		}},
		{"tenant quota", func(ctx context.Context) (bool, error) {
			value, err := client.GetTenantQuota(ctx, org)
			return len(value.Dimensions) != 0 && len(value.Dimensions[0].Scopes) != 0, err
		}},
		{"project quota", func(ctx context.Context) (bool, error) {
			value, err := client.GetProjectQuota(ctx, org, project)
			var order []string
			validScopes := false
			for _, row := range value.Dimensions {
				order = append(order, row.Dimension)
				if row.Dimension == "node_count" {
					validScopes = len(row.Scopes) == 2 && row.Scopes[0].Scope == "tenant" && row.Scopes[0].TargetId == org &&
						row.Scopes[1].Scope == "project" && row.Scopes[1].TargetId == project
				}
			}
			return validScopes && slices.IsSorted(order), err
		}},
		{"cluster template and version", func(ctx context.Context) (bool, error) {
			const typeID = "gpu-training"
			head, err := client.GetClusterType(ctx, region, typeID)
			if err != nil || head.Uid == nil || head.CreatedAt == nil || head.UpdatedAt == nil || len(head.NodePools) == 0 {
				return false, err
			}
			id := uuid.MustParse("22222222-2222-2222-2222-222222222222")
			version, err := client.GetClusterTypeVersion(ctx, region, typeID, id)
			return version.VersionId != nil && *version.VersionId == id && version.Uid != nil && *version.Uid == *head.Uid &&
				version.CreatedAt != nil && version.CreatedAt.After(*head.CreatedAt) && version.UpdatedAt != nil && version.UpdatedAt.Equal(*head.UpdatedAt) &&
				len(version.NodePools) > 0 && version.NodePools[0].Uid != nil && head.NodePools[0].Uid != nil &&
				*version.NodePools[0].Uid == *head.NodePools[0].Uid, err
		}},
		{"hosted template", func(ctx context.Context) (bool, error) {
			value, err := client.GetClusterType(ctx, region, "cpu-general")
			return value.K8s != nil && value.K8s.ControlPlane.Type == "hcp", err
		}},
		{"bare metal template version", func(ctx context.Context) (bool, error) {
			id := uuid.MustParse("dddddddd-0000-4000-8000-000000000004")
			value, err := client.GetClusterTypeVersion(ctx, region, "gpu-chain", id)
			return value.VersionId != nil && *value.VersionId == id && value.K8s == nil, err
		}},
	} {
		t.Run(check.name, func(t *testing.T) {
			if ok, err := check.read(t.Context()); !ok || err != nil {
				t.Fatalf("catalog read returned an incomplete result or an error: %v", err)
			}
		})
	}
}

func TestGetAddressPoolReturnsZeroOnAScopeError(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		reply := sdkJSONReply(http.StatusOK, `{"id":"other","routable":true}`)
		reply.Header.Set("X-Request-Id", "pool-scope")
		return reply, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := client.GetAddressPool(t.Context(), "region", "requested")
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusOK || failure.Operation != "getAddressPool" ||
		failure.RequestID != "pool-scope" || pool.Id != nil || pool.Routable {
		t.Fatalf("pool = %+v, error = %v", pool, err)
	}
}

func TestAllRegionsStopsOnAnIncompleteCatalog(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, `{"regions":[{"id":"east","type":"regional"}]}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	for row, err := range client.AllRegions(t.Context()) {
		attempts++
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if row != (k0rdent.Region{}) || !ok || failure.Operation != "listRegions" {
			t.Fatalf("iterator yielded %#v and %v", row, err)
		}
	}
	if attempts != 1 {
		t.Fatalf("iterator yielded %d results, want 1", attempts)
	}
}

func TestSDKKubeconfigMetadataAgainstTheFakeContract(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	transport := spectest.CheckedTransport(t, server.Endpoint(), func(req *http.Request) (*http.Response, error) {
		resp, err := server.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusOK && strings.HasSuffix(req.URL.Path, "/kubeconfig") {
			if resp.Header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
				t.Error("the kubeconfig download must be a non-cacheable attachment")
			}
		}
		return resp, err
	}, nil)
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(transport),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	const region, project = "us-texas-1", "demo"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, test := range []struct {
		id      string
		display *string
		status  k0rdent.KubeconfigStatus
	}{
		{"issued", nil, k0rdent.KubeconfigStatusActive},
		{"unissued", new("fake-kubeconfig-fails"), k0rdent.KubeconfigStatusFailed},
	} {
		request := sdk.NewClusterCreateRequest("/v1/regions/us-texas-1/compute/cluster-types/cpu-general")
		request.Id, request.DisplayName = &test.id, test.display
		if _, err := client.CreateCluster(ctx, region, project, request); err != nil {
			t.Fatal(err)
		}
		if _, err := client.WaitForCluster(ctx, region, project, test.id, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		var page k0rdent.KubeconfigPage
		for range 4 {
			page, err = client.ListKubeconfigs(ctx, region, project, test.id, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Kubeconfigs) > 0 {
				break
			}
		}
		if page.Total != 1 || len(page.Kubeconfigs) != 1 {
			t.Fatalf("%s kubeconfig page = %+v", test.id, page)
		}
		config := page.Kubeconfigs[0]
		path := "/v1/regions/" + region + "/projects/" + project + "/compute/clusters/" + test.id + "/kubeconfig"
		if config.Status == nil || *config.Status != test.status || config.Id == nil || config.Uid == nil ||
			config.SelfLink == nil || *config.SelfLink != path || (config.FailureReason != nil) != (test.status == k0rdent.KubeconfigStatusFailed) {
			t.Fatalf("%s kubeconfig metadata = %+v", test.id, config)
		}
		if test.status == k0rdent.KubeconfigStatusActive {
			body, err := client.GetClusterKubeconfig(ctx, region, project, test.id)
			if err != nil || !strings.Contains(string(body), "kind: Config") {
				t.Fatalf("issued kubeconfig did not return a YAML configuration: %v", err)
			}
		}
	}
}

func TestEmptyLegacyComputeListsAgainstTheFake(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(server),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for cluster, err := range client.AllClusters(t.Context(), "us-texas-1", "demo", &k0rdent.ListClustersParams{PageSize: new(1)}) {
		t.Fatalf("empty cursor list yielded cluster %q, %v", cluster.Id, err)
	}
	for group, err := range client.AllInstanceGroups(t.Context(), "us-texas-1", "demo", &k0rdent.ListInstanceGroupsParams{PageSize: new(1)}) {
		t.Fatalf("empty cursor list yielded instance group %q, %v", group.Id, err)
	}
}

func TestSDKConstructorRejectsInvalidRetrySettings(t *testing.T) {
	for _, test := range []struct {
		name   string
		policy sdk.RetryPolicy
	}{
		{"negative retries", sdk.RetryPolicy{Retries: -1, AttemptTimeout: time.Second}},
		{"zero attempt timeout", sdk.RetryPolicy{}},
		{"negative attempt timeout", sdk.RetryPolicy{AttemptTimeout: -time.Second}},
		{"negative backoff limit", sdk.RetryPolicy{AttemptTimeout: time.Second, MaxRetryAfter: -time.Second}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.NewWithRetryPolicy("https://example.test", test.policy)
			if client != nil || err == nil {
				t.Fatalf("constructor returned %v, %v", client, err)
			}
		})
	}
}

func TestSDKConstructorKeepsAnInvalidBearerOutOfTheError(t *testing.T) {
	const bearer = "private-fixture-token"
	client, err := sdk.New("https://example.test", k0rdent.WithBearerToken(bearer+"\n"))
	if client != nil || err == nil || strings.Contains(err.Error(), bearer) {
		t.Fatal("constructor did not reject the bearer safely")
	}
}

func TestSDKConstructorRejectsNilOptions(t *testing.T) {
	client, err := sdk.New("https://example.test", nil)
	if client != nil || err == nil {
		t.Fatalf("constructor returned %v, %v for a nil option", client, err)
	}
}

func TestSDKConstructorRejectsNilGeneratedClientOptions(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithClientOption(nil))
	if client != nil || err == nil || !strings.Contains(err.Error(), "generated client option is nil") {
		t.Fatalf("constructor returned %v, %v for a nil generated client option", client, err)
	}
}

func TestSDKConstructorRejectsNegativeHTTPTimeout(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTimeout(-time.Second))
	if client != nil || err == nil {
		t.Fatalf("constructor returned %v, %v for a negative HTTP timeout", client, err)
	}
}

func TestSDKHTTPFailuresShareTheSameTypedError(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			wantMessage := http.StatusText(status)
			wantID := fmt.Sprintf("fixture-%d", status)
			body := fmt.Sprintf(`{"error":{"code":%d,"message":%q,"requestId":%q}}`, status, wantMessage, wantID)
			transport := transportFunc(func(*http.Request) (*http.Response, error) {
				return sdkJSONReply(status, body), nil
			})
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second},
				k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.GetNetwork(t.Context(), "us-texas-1", "demo", "fabric")
			var failure *k0rdent.APIError
			if !errors.As(err, &failure) || failure.StatusCode != status || failure.Code != status ||
				failure.Message != wantMessage || failure.RequestID != wantID {
				t.Fatalf("response returned %v, want status and code %d, message %q and request ID %q", err, status, wantMessage, wantID)
			}
		})
	}
}

func TestOperationDoesNotTreatTokenEndpoint404AsResourceAbsence(t *testing.T) {
	const mint = "/v1/regions/global/auth/token"
	requests := 0
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodPost || req.URL.Path != mint {
			t.Fatalf("unexpected request after mint refusal: %s %s", req.Method, req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":404,"message":"issuer gone","requestId":"issuer-404"}}`)),
		}, nil
	})
	credential := k0rdent.NewServiceAccountCredential("test-account", "synthetic-secret", nil)
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport), k0rdent.WithCredential(credential))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
	var apiErr *k0rdent.APIError
	if !errors.Is(err, k0rdent.ErrTokenMint) || errors.Is(err, k0rdent.ErrNotFound) || !errors.As(err, &apiErr) ||
		apiErr.RequestID != "issuer-404" || requests != 1 {
		t.Fatalf("read returned %v after %d mint requests", err, requests)
	}
}

func TestSDKRefusedRedirectRetainsResponseMetadata(t *testing.T) {
	grant, err := sdk.NewAPIKeyGrant("synthetic-api-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, client *sdk.Client) error {
		_, err := client.GetCluster(ctx, "us-texas-1", "demo", "example", nil)
		return err
	}
	for _, test := range []struct {
		name, operation, method string
		automaticMint           bool
		call                    func(context.Context, *sdk.Client) error
	}{
		{"read", "getCluster", http.MethodGet, false, read},
		{"automatic mint", "mintToken", http.MethodPost, true, read},
		{"explicit JSON mint", "mintToken", http.MethodPost, false, func(ctx context.Context, client *sdk.Client) error {
			_, err := client.MintToken(ctx, grant)
			return err
		}},
		{"explicit form mint", "mintToken", http.MethodPost, false, func(ctx context.Context, client *sdk.Client) error {
			form := k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new("fixture-refresh-token")}
			_, err := client.MintTokenWithFormData(ctx, form)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != test.method || calls != 1 {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusTemporaryRedirect, Status: "307 Temporary Redirect", Body: http.NoBody,
					Header: http.Header{"Location": {"/other"}, "X-Request-Id": {"redirect-request"}}}, nil
			})
			options := []k0rdent.Option{k0rdent.WithTransport(transport)}
			if test.automaticMint {
				options = append(options, k0rdent.WithCredential(k0rdent.NewAPIKeyCredential("synthetic-api-key", nil)))
			}
			client, err := sdk.New("https://example.test", options...)
			if err != nil {
				t.Fatal(err)
			}
			err = test.call(t.Context(), client)
			var apiErr *k0rdent.APIError
			var redirect *url.Error
			if calls != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTemporaryRedirect ||
				apiErr.RequestID != "redirect-request" || apiErr.Operation != test.operation || !errors.As(err, &redirect) ||
				errors.Is(err, k0rdent.ErrTokenMint) != test.automaticMint {
				t.Fatalf("redirect returned %v after %d requests, API error = %+v", err, calls, apiErr)
			}
			if strings.Contains(apiErr.ErrorWithoutRequestID(), "redirect-request") || !strings.Contains(apiErr.Error(), "redirect-request") {
				t.Fatal("redirect error did not honor request ID formatting")
			}
		})
	}
}

func TestSDKRedirectKeepsLocationDetailsOutOfErrors(t *testing.T) {
	const private = "synthetic-private-value"
	for _, test := range []struct{ name, location, diagnostic string }{
		{"absolute", "https://example:" + private + "@other.test/" + private + "?key=" + private + "#" + private, "https://other.test"},
		{"relative", "/" + private + "?key=" + private, "https://example.test"},
		{"malformed", "/%zz?key=" + private, "invalid destination"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls != 1 || req.Header.Get("Authorization") != "Bearer "+private {
					t.Fatal("expected only the original request with its bearer token")
				}
				return &http.Response{StatusCode: http.StatusTemporaryRedirect, Status: "307 Temporary Redirect", Body: http.NoBody,
					Header: http.Header{"Location": {test.location}, "X-Request-Id": {"redirect-request"}}}, nil
			})
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{Retries: 2, AttemptTimeout: time.Second},
				k0rdent.WithTransport(transport), k0rdent.WithBearerToken(private))
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
			var failure *k0rdent.APIError
			if !errors.As(err, &failure) || failure.StatusCode != http.StatusTemporaryRedirect ||
				failure.Operation != "getCluster" || failure.RequestID != "redirect-request" {
				t.Fatal("want HTTP status, operation and request ID in the redirect error")
			}
			if strings.Contains(err.Error(), private) || strings.Contains(failure.Error(), private) ||
				strings.Contains(failure.Header.Get("Location"), private) || !strings.Contains(err.Error(), test.diagnostic) {
				t.Fatal("redirect error exposed private location details or omitted the destination diagnostic")
			}
		})
	}
}

func TestSDKTimeoutDistinguishesAnAttemptFromACancelledWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests []string
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			requests = append(requests, req.Method)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second}, k0rdent.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
		if !errors.Is(err, k0rdent.ErrAttemptTimeout) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("read attempt timeout = %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		err = client.DeleteNetwork(ctx, "us-texas-1", "demo", "example")
		var apiErr *k0rdent.APIError
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, k0rdent.ErrAttemptTimeout) ||
			!errors.As(err, &apiErr) || apiErr.Operation != "deleteNetwork" ||
			!strings.Contains(err.Error(), "deleteNetwork") || !slices.Equal(requests, []string{http.MethodGet, http.MethodDelete}) {
			t.Fatalf("write cancellation = %v, requests = %v", err, requests)
		}
	})
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestReadRetriesTransportAndHTTPDateThenAcceptsJSONSuffix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests int
		var retryAt time.Time
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			}
			requests++
			switch requests {
			case 1:
				return nil, io.ErrUnexpectedEOF
			case 2:
				retryAt = time.Now().UTC().Add(5 * time.Second).Truncate(time.Second)
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Retry-After": {retryAt.Format(http.TimeFormat)}},
					Body:       http.NoBody,
				}, nil
			case 3:
				if !time.Now().Equal(retryAt) {
					t.Fatalf("retried at %v, want %v", time.Now(), retryAt)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/vnd.k0rdent.v1+json; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"example","futureField":true}`)),
				}, nil
			default:
				t.Fatalf("unexpected read attempt %d", requests)
				return nil, nil
			}
		})
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		cluster, err := client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
		if err != nil || requests != 3 || cluster.Id != "example" {
			t.Fatalf("read returned %q after %d attempts, %v", cluster.Id, requests, err)
		}
	})
}

func TestSinglePageIteratorsUseOneRequestPerList(t *testing.T) {
	const sshPath = "/v1/regions/us-texas-1/projects/demo/compute/clusters/example/ssh-access"
	const groupsPath = "/v1/regions/us-texas-1/projects/demo/networking/security-groups-effective"
	var requests []string
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.URL.Path)
		var body string
		switch req.URL.Path {
		case sshPath:
			body = `[{"username":"alex"},{"username":"sam"}]`
		case groupsPath:
			if got := req.URL.Query().Encode(); got != "objectId=example&objectKind=cluster" {
				t.Fatalf("effective security groups query = %q", got)
			}
			body = `{"object":{"kind":"cluster","id":"example","uid":"00000000-0000-4000-8000-000000000001"},"vpcs":[` +
				`{"id":"first","securityGroups":[{"id":"bound","ruleCount":4294967297}],"securityGroupRules":{"ingress":[],"egress":[]}},` +
				`{"id":"second","securityGroups":[],"securityGroupRules":{"ingress":[],"egress":[]}}]}`
		default:
			t.Fatalf("unexpected list request %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	users := client.AllClusterSSHAccess(t.Context(), "us-texas-1", "demo", "example")
	groups := client.AllSecurityGroupsEffective(t.Context(), "us-texas-1", "demo", &k0rdent.ListSecurityGroupsEffectiveParams{
		ObjectKind: "cluster", ObjectId: "example",
	})
	if len(requests) != 0 {
		t.Fatal("list ran before iteration")
	}
	var usernames, vpcs []string
	for user, err := range users {
		if err != nil {
			t.Fatal(err)
		}
		usernames = append(usernames, user.Username)
	}
	for block, err := range groups {
		if err != nil {
			t.Fatal(err)
		}
		if block.Id == "first" && (len(block.SecurityGroups) != 1 || block.SecurityGroups[0].RuleCount != 4294967297) {
			t.Fatalf("first VPC groups = %+v", block.SecurityGroups)
		}
		vpcs = append(vpcs, block.Id)
	}
	if !slices.Equal(usernames, []string{"alex", "sam"}) || !slices.Equal(vpcs, []string{"first", "second"}) {
		t.Fatalf("iterators returned users %v and VPCs %v", usernames, vpcs)
	}
	if want := []string{sshPath, groupsPath}; !slices.Equal(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

func TestAllClusterTypesUsesOffsetsWithLegacyPageSize(t *testing.T) {
	var queries []string
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		queries = append(queries, req.URL.Query().Encode())
		switch req.URL.Query().Get("offset") {
		case "":
			return sdkJSONReply(http.StatusOK, `{"clusterTypes":[{"id":"first"}]}`), nil
		case "0":
			return sdkJSONReply(http.StatusOK, `{"clusterTypes":[{"id":"first"}],"offset":0,"limit":1,"totalCount":2}`), nil
		case "1":
			return sdkJSONReply(http.StatusOK, `{"clusterTypes":[{"id":"second"}],"offset":1,"limit":1,"totalCount":2}`), nil
		default:
			t.Fatalf("unexpected request %s", req.URL)
			return nil, nil
		}
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	params := &k0rdent.ListClusterTypesParams{PageSize: new(1), IncludeDeprecated: new(true)}
	page, err := client.ListClusterTypes(t.Context(), "us-texas-1", params)
	if err != nil || len(page.ClusterTypes) != 1 {
		t.Fatalf("legacy single page returned %+v, %v", page, err)
	}
	var ids []string
	for clusterType, err := range client.AllClusterTypes(t.Context(), "us-texas-1", params) {
		if err != nil || clusterType.Id == nil {
			t.Fatalf("iterator yielded %+v, %v", clusterType, err)
		}
		ids = append(ids, *clusterType.Id)
	}
	wantQueries := []string{"includeDeprecated=true&includeUnavailable=true&pageSize=1", "includeDeprecated=true&includeUnavailable=true&limit=1&offset=0", "includeDeprecated=true&includeUnavailable=true&limit=1&offset=1"}
	if !slices.Equal(ids, []string{"first", "second"}) || !slices.Equal(queries, wantQueries) {
		t.Fatalf("visited %v, requests %v", ids, queries)
	}
	if params.Offset != nil || params.Limit != nil || params.PageSize == nil || *params.PageSize != 1 {
		t.Fatalf("iterator changed caller options: %+v", params)
	}
}

func TestAllClusterTypesRejectsUnusablePagingOptions(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("invalid options reached %s", req.URL)
		return nil, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		params k0rdent.ListClusterTypesParams
	}{
		{"unsupported token", k0rdent.ListClusterTypesParams{PageToken: new("next")}},
		{"mixed paging styles", k0rdent.ListClusterTypesParams{PageSize: new(1), IncludeTotal: new(false)}},
		{"negative page size", k0rdent.ListClusterTypesParams{PageSize: new(-1)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var failures []error
			for item, err := range client.AllClusterTypes(t.Context(), "us-texas-1", &test.params) {
				if item.Id != nil || err == nil {
					t.Fatalf("invalid options yielded %+v, %v", item, err)
				}
				failures = append(failures, err)
			}
			var apiErr *k0rdent.APIError
			if len(failures) != 1 || !errors.As(failures[0], &apiErr) || apiErr.Operation != "listClusterTypes" {
				t.Fatalf("want one typed list error, got %v", failures)
			}
		})
	}
}

func TestAllKubeconfigsChecksTheTotalAtTheEndOfTheList(t *testing.T) {
	for _, test := range []struct {
		name    string
		start   *string
		cursors []string
		pages   []string
		ids     []string
		fail    bool
	}{
		{
			name:    "complete from the beginning",
			cursors: []string{"", "next"},
			pages:   []string{`{"kubeconfigs":[{"id":"first"}],"total":2,"nextPageToken":"next"}`, `{"kubeconfigs":[{"id":"second"}],"total":2}`},
			ids:     []string{"first", "second"},
		},
		{
			name:    "total omitted throughout",
			cursors: []string{"", "next"},
			pages:   []string{`{"kubeconfigs":[{"id":"first"}],"nextPageToken":"next"}`, `{"kubeconfigs":[{"id":"second"}]}`},
			ids:     []string{"first", "second"},
		},
		{
			name:    "total omitted on continuation",
			cursors: []string{"", "next"},
			pages:   []string{`{"kubeconfigs":[{"id":"first"}],"total":2,"nextPageToken":"next"}`, `{"kubeconfigs":[{"id":"second"}]}`},
			ids:     []string{"first", "second"},
		},
		{
			name:    "continuation disappears early",
			cursors: []string{"", "next"},
			pages:   []string{`{"kubeconfigs":[{"id":"first"}],"total":3,"nextPageToken":"next"}`, `{"kubeconfigs":[{"id":"partial"}],"total":3}`},
			ids:     []string{"first"},
			fail:    true,
		},
		{
			name:    "final page changes the reported total",
			cursors: []string{"", "next"},
			pages:   []string{`{"kubeconfigs":[{"id":"first"}],"total":3,"nextPageToken":"next"}`, `{"kubeconfigs":[{"id":"partial"}],"total":2}`},
			ids:     []string{"first"},
			fail:    true,
		},
		{
			name:    "final page extends past the total",
			cursors: []string{"", "next"},
			pages:   []string{`{"kubeconfigs":[{"id":"first"}],"total":1,"nextPageToken":"next"}`, `{"kubeconfigs":[{"id":"extra"}],"total":1}`},
			ids:     []string{"first"},
			fail:    true,
		},
		{
			name:    "resume from an opaque cursor",
			start:   new("next"),
			cursors: []string{"next"},
			pages:   []string{`{"kubeconfigs":[{"id":"second"}],"total":2}`},
			ids:     []string{"second"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cursors, ids []string
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				i := len(cursors)
				if i >= len(test.pages) {
					t.Fatalf("unexpected page request %s", req.URL)
				}
				cursors = append(cursors, req.URL.Query().Get("pageToken"))
				return sdkJSONReply(http.StatusOK, test.pages[i]), nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			var failures []error
			params := &k0rdent.ListKubeconfigsParams{PageToken: test.start, PageSize: new(1)}
			for config, err := range client.AllKubeconfigs(t.Context(), "us-texas-1", "demo", "example", params) {
				if err != nil {
					failures = append(failures, err)
					continue
				}
				if config.Id == nil {
					t.Fatalf("kubeconfig omitted its ID: %+v", config)
				}
				ids = append(ids, *config.Id)
			}
			if !slices.Equal(cursors, test.cursors) || !slices.Equal(ids, test.ids) {
				t.Fatalf("requested %v, received %v, errors %v", cursors, ids, failures)
			}
			if test.fail {
				if len(failures) != 1 || !strings.Contains(failures[0].Error(), "reported total") {
					t.Fatalf("expected one incomplete-list error, got %v", failures)
				}
			} else if len(failures) != 0 {
				t.Fatalf("unexpected errors %v", failures)
			}
		})
	}
}

func TestAllKubeconfigsStopsAnEndlessCursorWalk(t *testing.T) {
	calls := 0
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		body := fmt.Sprintf(`{"kubeconfigs":[],"nextPageToken":"cursor-%d","total":0}`, calls)
		return sdkJSONReply(http.StatusOK, body), nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var failures []error
	for _, err := range client.AllKubeconfigs(ctx, "us-texas-1", "demo", "example", nil) {
		if err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) != 1 || !errors.Is(failures[0], behavior.ErrPageLimit) || calls != behavior.DefaultPageBudget {
		t.Fatalf("cursor walk made %d requests and returned %v", calls, failures)
	}
}

func TestListKubeconfigsChecksRecognizableSelfLinkScope(t *testing.T) {
	for _, tc := range []struct {
		name, link string
		bad        bool
	}{
		{"matching", "/v1/regions/r/projects/p/compute/clusters/wanted/kubeconfig", false},
		{"older link shape", "/kubeconfigs/kc-fixture", false},
		{"matching metadata alias", "/v1/regions/r/projects/p/compute/clusters/wanted/kubeconfigs/tested", false},
		{"matching download alias", "/v1/regions/r/projects/p/compute/clusters/wanted/kubeconfigs/tested/download", false},
		{"other cluster", "/v1/regions/r/projects/p/compute/clusters/other/kubeconfig", true},
		{"other cluster on metadata alias", "/v1/regions/r/projects/p/compute/clusters/other/kubeconfigs/tested", true},
		{"other project on download alias", "https://api.example.test/gateway/v1/regions/r/projects/other/compute/clusters/wanted/kubeconfigs/tested/download", true},
		{"other project", "https://api.example.test/gateway/v1/regions/r/projects/other/compute/clusters/wanted/kubeconfig", true},
		{"other region", "/v1/regions/other/projects/p/compute/clusters/wanted/kubeconfig", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://api.example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/regions/r/projects/p/compute/clusters/wanted/kubeconfigs" {
					t.Fatalf("read %s", req.URL)
				}
				reply := sdkJSONReply(http.StatusOK, `{"kubeconfigs":[{"id":"local"},{"id":"tested","selfLink":"`+tc.link+`"}],"total":2}`)
				reply.Header.Set("X-Request-ID", "kubeconfig-scope")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListKubeconfigs(t.Context(), "r", "p", "wanted", nil)
			if tc.bad {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listKubeconfigs" || failure.StatusCode != http.StatusOK ||
					failure.RequestID != "kubeconfig-scope" || failure.Message != "response identifies a kubeconfig for a different cluster, project, or region" ||
					page.Kubeconfigs != nil || page.Total != 0 {
					t.Fatalf("page = %+v, error = %v", page, err)
				}
				return
			}
			if err != nil || page.Total != 2 || len(page.Kubeconfigs) != 2 {
				t.Fatalf("page = %+v, error = %v", page, err)
			}
		})
	}
}

func TestListKubeconfigsRequiresANonnegativeTotal(t *testing.T) {
	for _, test := range []struct {
		name, body string
		valid      bool
		total      int64
	}{
		{"omitted", `{"kubeconfigs":[]}`, false, 0},
		{"null", `{"kubeconfigs":[],"total":null}`, false, 0},
		{"negative", `{"kubeconfigs":[],"total":-1}`, false, 0},
		{"zero", `{"kubeconfigs":[],"total":0}`, true, 0},
		{"wide", `{"kubeconfigs":[{"id":"first"}],"nextPageToken":"next","total":4294967297}`, true, 4294967297},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				response := sdkJSONReply(http.StatusOK, test.body)
				response.Header.Set("X-Request-Id", "kubeconfig-page")
				return response, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListKubeconfigs(t.Context(), "us-texas-1", "demo", "example", nil)
			if test.valid {
				if err != nil || page.Kubeconfigs == nil || page.Total != test.total {
					t.Fatalf("list returned %+v, %v", page, err)
				}
				return
			}
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || apiErr.Operation != "listKubeconfigs" ||
				apiErr.RequestID != "kubeconfig-page" || page.Kubeconfigs != nil || page.Total != 0 {
				t.Fatalf("want a zero page and typed response error, got %+v, %v", page, err)
			}
		})
	}
}

func TestAllNetworksForwardsEachPagerQuery(t *testing.T) {
	for _, test := range []struct {
		name   string
		params k0rdent.ListNetworksParams
		query  []string
		pages  []string
		ids    []string
	}{
		{
			name: "offset without total",
			params: k0rdent.ListNetworksParams{
				Offset: new(k0rdent.Offset(3)), Limit: new(k0rdent.Limit(1)),
				IncludeTotal: new(false), Owner: new(k0rdent.ListNetworksParamsOwner("tenant")),
			},
			query: []string{"includeTotal=false&limit=1&offset=3&owner=tenant", "includeTotal=false&limit=1&offset=4&owner=tenant"},
			pages: []string{`{"offset":3,"limit":1,"networks":[{"id":"a","type":"nvlink"}]}`, `{"offset":4,"limit":1,"networks":[]}`},
			ids:   []string{"a"},
		},
		{
			name: "cursor",
			params: k0rdent.ListNetworksParams{
				PageToken: new("start"), PageSize: new(1), Owner: new(k0rdent.ListNetworksParamsOwner("tenant")),
			},
			query: []string{"owner=tenant&pageSize=1&pageToken=start", "owner=tenant&pageSize=1&pageToken=end"},
			pages: []string{`{"nextPageToken":"end","offset":0,"limit":1,"totalCount":20,"networks":[{"id":"a","type":"nvlink"}]}`, `{"totalCount":20,"networks":[{"id":"b","type":"nvlink"}]}`},
			ids:   []string{"a", "b"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests, ids := listNetworkPages(t, test.params, test.pages)
			if !slices.Equal(requests, test.query) || !slices.Equal(ids, test.ids) {
				t.Fatalf("requests %v, IDs %v, want %v and %v", requests, ids, test.query, test.ids)
			}
		})
	}
}

func TestAllNetworksReturnsOneErrorOnARepeatedCursor(t *testing.T) {
	var cursors []string
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		cursor := req.URL.Query().Get("pageToken")
		cursors = append(cursors, cursor)
		switch len(cursors) {
		case 1:
			return sdkJSONReply(http.StatusOK, `{"nextPageToken":"next","networks":[{"id":"first","type":"nvlink"}]}`), nil
		case 2:
			return sdkJSONReply(http.StatusOK, `{"nextPageToken":"next","networks":[{"id":"duplicate","type":"nvlink"}]}`), nil
		default:
			t.Fatalf("unexpected page request at cursor %q", cursor)
			return nil, nil
		}
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var failures []error
	params := &k0rdent.ListNetworksParams{PageToken: new("start"), PageSize: new(1)}
	for g, err := range client.AllNetworks(t.Context(), "us-texas-1", "demo", params) {
		if err != nil {
			failures = append(failures, err)
		} else {
			ids = append(ids, g.ID)
		}
	}
	if !slices.Equal(cursors, []string{"start", "next"}) || !slices.Equal(ids, []string{"first"}) ||
		len(failures) != 1 || !strings.Contains(failures[0].Error(), "repeated a continuation cursor") {
		t.Fatalf("requested %v, yielded %v, errors %v", cursors, ids, failures)
	}
}

func TestAllNetworksStopsOnMalformedPages(t *testing.T) {
	for _, test := range []struct {
		name         string
		params       k0rdent.ListNetworksParams
		firstPage    string
		lastPage     string
		wantError    string
		wantAPIError bool
	}{
		{
			name:         "offset gets continuation cursor",
			firstPage:    `{"offset":0,"limit":1,"totalCount":2,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:     `{"offset":1,"limit":1,"totalCount":2,"nextPageToken":"more","networks":[{"id":"unexpected","type":"nvlink"}]}`,
			wantError:    "continuation cursor for an offset request",
			wantAPIError: true,
		},
		{
			name:         "offset gets a network from another project",
			firstPage:    `{"offset":0,"limit":1,"totalCount":2,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:     `{"offset":1,"limit":1,"totalCount":2,"networks":[{"id":"second","type":"nvlink","selfLink":"/v1/regions/us-texas-1/projects/another/networking/networks/second"}]}`,
			wantError:    "different network, region, or project",
			wantAPIError: true,
		},
		{
			name:         "offset gets an unreadable network",
			firstPage:    `{"offset":0,"limit":1,"totalCount":2,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:     `{"offset":1,"limit":1,"totalCount":2,"networks":[{"id":"unexpected","type":"nvlink","evpn":{"type":"l2vpn"}}]}`,
			wantError:    "response contains an unreadable network",
			wantAPIError: true,
		},
		{
			name:         "scope check survives an unreadable row",
			firstPage:    `{"offset":0,"limit":1,"totalCount":3,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:     `{"offset":1,"limit":2,"totalCount":3,"networks":[{"id":"unreadable","type":"nvlink","evpn":{}},{"id":"foreign","type":"nvlink","evpn":{},"selfLink":"/v1/regions/us-texas-1/projects/another/networking/networks/foreign"}]}`,
			wantError:    "different network, region, or project",
			wantAPIError: true,
		},
		{
			name:      "offset total shrinks",
			firstPage: `{"offset":0,"limit":1,"totalCount":2,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:  `{"offset":1,"limit":1,"totalCount":1,"networks":[]}`,
			wantError: "reported total changed from 2 to 1",
		},
		{
			name:      "offset page extends past the total",
			firstPage: `{"offset":0,"limit":1,"totalCount":2,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:  `{"offset":1,"limit":2,"totalCount":2,"networks":[{"id":"second","type":"nvlink"},{"id":"extra","type":"nvlink"}]}`,
			wantError: "page extends beyond the reported total",
		},
		{
			name:         "offset gets a null collection",
			firstPage:    `{"offset":0,"limit":1,"networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:     `{"offset":1,"limit":1,"networks":null}`,
			wantError:    "required array networks",
			wantAPIError: true,
		},
		{
			name:         "cursor gets a missing collection",
			params:       k0rdent.ListNetworksParams{PageSize: new(1)},
			firstPage:    `{"nextPageToken":"next","networks":[{"id":"first","type":"nvlink"}]}`,
			lastPage:     `{}`,
			wantError:    "required array networks",
			wantAPIError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			pages := []string{test.firstPage, test.lastPage}
			var requests int
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if requests == len(pages) {
					t.Fatalf("extra page requested: %s", req.URL)
				}
				body := pages[requests]
				requests++
				response := sdkJSONReply(http.StatusOK, body)
				response.Header.Set("X-Request-Id", "network-page")
				return response, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			var failures []error
			for network, err := range client.AllNetworks(t.Context(), "us-texas-1", "demo", &test.params) {
				if err != nil {
					failures = append(failures, err)
					continue
				}
				ids = append(ids, network.ID)
			}
			if requests != len(pages) || !slices.Equal(ids, []string{"first"}) ||
				len(failures) != 1 || !strings.Contains(failures[0].Error(), test.wantError) {
				t.Fatalf("%d requests, yielded %v, errors %v", requests, ids, failures)
			}
			if test.wantAPIError {
				var apiErr *k0rdent.APIError
				if !errors.As(failures[0], &apiErr) || apiErr.StatusCode != http.StatusOK ||
					apiErr.Operation != "listNetworks" || apiErr.RequestID != "network-page" {
					t.Fatalf("error lost the malformed reply's metadata: %+v", failures[0])
				}
			}
		})
	}
}

func listNetworkPages(t *testing.T, params k0rdent.ListNetworksParams, pages []string) ([]string, []string) {
	t.Helper()
	var requests, ids []string
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		offset := len(requests)
		requests = append(requests, req.URL.Query().Encode())
		if offset >= len(pages) {
			t.Fatalf("extra page requested: %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(pages[offset])),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	for network, err := range client.AllNetworks(t.Context(), "us-texas-1", "demo", &params) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, network.ID)
	}
	return requests, ids
}

func TestAllNetworksStopsOnAnEmptyPageBeforeTotal(t *testing.T) {
	var offsets []string
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		offset := req.URL.Query().Get("offset")
		offsets = append(offsets, offset)
		switch offset {
		case "0":
			return sdkJSONReply(http.StatusOK, `{"offset":0,"limit":2,"totalCount":3,"networks":[{"id":"first","type":"nvlink"},{"id":"second","type":"nvlink"}]}`), nil
		case "2":
			return sdkJSONReply(http.StatusOK, `{"offset":2,"limit":2,"networks":[]}`), nil
		default:
			t.Fatalf("unexpected fetch at offset %q", offset)
			return nil, nil
		}
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	params := k0rdent.ListNetworksParams{Limit: new(int32(2))}
	var ids []string
	for network, err := range client.AllNetworks(t.Context(), "us-texas-1", "demo", &params) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, network.ID)
	}
	if !slices.Equal(ids, []string{"first", "second"}) || !slices.Equal(offsets, []string{"0", "2"}) {
		t.Fatalf("requested %v, yielded %v", offsets, ids)
	}
}

const addressPoolListPath = "/v1/regions/us-texas-1/networking/address-pools"

func TestAllAddressPoolsFetchesOffsetPagesLazily(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == addressPoolListPath {
			requests++
		}
		return server.RoundTrip(req)
	})
	client := newIteratorClient(t, server, nil, transport)
	params := &k0rdent.ListAddressPoolsParams{Offset: new(k0rdent.Offset(0)), Limit: new(k0rdent.Limit(1))}
	sequence := client.AllAddressPools(t.Context(), "us-texas-1", params)
	if requests != 0 {
		t.Fatalf("creating the iterator made %d list requests", requests)
	}
	var ids []string
	for pool, err := range sequence {
		if err != nil {
			t.Fatal(err)
		}
		if pool.Id == nil {
			t.Fatal("address pool has no ID")
		}
		ids = append(ids, *pool.Id)
		if requests != len(ids) {
			t.Fatalf("%d items caused %d list requests", len(ids), requests)
		}
		if len(ids) == 3 {
			break
		}
	}
	if !slices.Equal(ids, []string{"tenant", "cluster-local", "vip"}) || requests != 3 {
		t.Fatalf("early break yielded %v after %d list requests", ids, requests)
	}
}

func TestAllWebhookDeliveriesFetchesCursorPagesLazily(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	deliveryPath := ""
	requests := 0
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == deliveryPath {
			requests++
		}
		return server.RoundTrip(req)
	})
	client := newIteratorClient(t, server, nil, transport)
	created, err := client.CreateWebhookSubscription(t.Context(), k0rdent.CreateWebhookSubscriptionJSONRequestBody{
		Url: "https://example.test/fake-delivery-history",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.RotateWebhookSubscriptionSecret(t.Context(), created.Id, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.RotateWebhookSubscriptionSecret(t.Context(), created.Id,
		&k0rdent.RotateWebhookSubscriptionSecretJSONRequestBody{Overlap: new(false)}); err != nil {
		t.Fatal(err)
	}
	deliveryPath = "/v1/regions/global/notifications/webhooks/" + created.Id.String() + "/deliveries"
	sequence := client.AllWebhookDeliveries(t.Context(), created.Id, &k0rdent.ListWebhookDeliveriesParams{Limit: new(1)})
	if requests != 0 {
		t.Fatalf("creating the iterator made %d delivery requests", requests)
	}
	var statuses []k0rdent.WebhookDeliveryStatus
	for delivery, err := range sequence {
		if err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, delivery.Status)
		if requests != len(statuses) {
			t.Fatalf("%d items caused %d delivery requests", len(statuses), requests)
		}
		if len(statuses) == 2 {
			break
		}
	}
	if !slices.Equal(statuses, []k0rdent.WebhookDeliveryStatus{"queued", "failed"}) || requests != 2 {
		t.Fatalf("early break yielded %v after %d delivery requests", statuses, requests)
	}
}

func TestAllAddressPoolsHonorsRetryAfterOnALaterPage(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		throttled := false
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == addressPoolListPath {
				requests++
				if req.URL.Query().Get("offset") == "1" && !throttled {
					throttled = true
					response := sdkJSONReply(http.StatusTooManyRequests, `{"error":{"code":429,"message":"busy"}}`)
					response.Header.Set("Retry-After", "3")
					return response, nil
				}
			}
			return server.RoundTrip(req)
		})
		policy := &sdk.RetryPolicy{Retries: 1, AttemptTimeout: time.Second, MaxRetryAfter: time.Minute}
		client := newIteratorClient(t, server, policy, transport)
		params := &k0rdent.ListAddressPoolsParams{Offset: new(k0rdent.Offset(0)), Limit: new(k0rdent.Limit(1))}
		started := time.Now()
		var ids []string
		for pool, err := range client.AllAddressPools(t.Context(), "us-texas-1", params) {
			if err != nil {
				t.Fatal(err)
			}
			if pool.Id == nil {
				t.Fatal("address pool has no ID")
			}
			ids = append(ids, *pool.Id)
			wantRequests := len(ids)
			if len(ids) == 2 {
				wantRequests = 3
			}
			if requests != wantRequests {
				t.Fatalf("%d items caused %d list requests, want %d", len(ids), requests, wantRequests)
			}
			if len(ids) == 2 {
				break
			}
		}
		if !slices.Equal(ids, []string{"tenant", "cluster-local"}) || !throttled || requests != 3 {
			t.Fatalf("walk yielded %v after %d list requests, throttled = %v", ids, requests, throttled)
		}
		if elapsed := time.Since(started); elapsed != 3*time.Second {
			t.Fatalf("later-page retry waited %v, want 3s", elapsed)
		}
	})
}

func TestAllAddressPoolsYieldsAFailedFakePageOnce(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == addressPoolListPath {
			requests++
			if req.URL.Query().Get("offset") == "1" {
				return sdkJSONReply(http.StatusBadRequest, `{"error":{"code":400,"message":"stop here"}}`), nil
			}
		}
		return server.RoundTrip(req)
	})
	client := newIteratorClient(t, server, nil, transport)
	params := &k0rdent.ListAddressPoolsParams{Offset: new(k0rdent.Offset(0)), Limit: new(k0rdent.Limit(1))}
	var ids []string
	var failures []error
	for pool, err := range client.AllAddressPools(t.Context(), "us-texas-1", params) {
		if err != nil {
			failures = append(failures, err)
		} else {
			if pool.Id == nil {
				t.Fatal("address pool has no ID")
			}
			ids = append(ids, *pool.Id)
		}
	}
	var apiErr *k0rdent.APIError
	if !slices.Equal(ids, []string{"tenant"}) || requests != 2 || len(failures) != 1 ||
		!errors.As(failures[0], &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Operation != "listAddressPools" {
		t.Fatalf("walk yielded %v and %v after %d list requests", ids, failures, requests)
	}
}

func newIteratorClient(t *testing.T, server *fake.Transport, policy *sdk.RetryPolicy, transport http.RoundTripper) *sdk.Client {
	t.Helper()
	id, secret := server.ServiceAccount()
	options := []k0rdent.Option{
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)),
		k0rdent.WithTransport(transport),
	}
	if policy == nil {
		client, err := sdk.New(server.Endpoint(), options...)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	client, err := sdk.NewWithRetryPolicy(server.Endpoint(), *policy, options...)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// choice-fields
func TestQuotaErrorsExposeMetadataByReason(t *testing.T) {
	const body = `{"error":{"code":409,"message":"conflict","details":[
		{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"cores","requested":12,"admissible":2,
		 "bindingScope":"future-scope","scopes":[{"scope":"future-scope","targetId":"demo","limit":8,"used":6,"headroom":2}]}},
		{"reason":"QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED","metadata":{"dimension":"cores","blockedScopes":9007199254740993,"report":"/report","futureField":true}},
		{"reason":"NEW_REASON","metadata":{"kind":"recovery"}},
		{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"cores","requested":12,"admissible":0,
		 "scopes":[{"scope":"project","targetId":"demo","limit":0,"used":0,"headroom":0}]}}
	]}}`
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %v", err)
	}
	details := apiErr.StructuredDetails()
	if len(details) != 4 {
		t.Fatalf("got %d structured details, want 4", len(details))
	}
	refusal, ok := details[0].AsQuotaRefusal()
	if !ok || refusal.Admissible != 2 || refusal.Requested != 12 || refusal.BindingScope == nil || *refusal.BindingScope != "future-scope" {
		t.Fatalf("quota refusal: %+v", refusal)
	}
	if refusal.Scopes == nil || len(*refusal.Scopes) != 1 ||
		(*refusal.Scopes)[0] != (k0rdent.QuotaRefusalScope{Scope: "future-scope", TargetId: "demo", Limit: 8, Used: 6, Headroom: 2}) {
		t.Fatalf("quota scopes: %+v", refusal.Scopes)
	}
	if acknowledgement, ok := details[1].AsQuotaEnforcementAcknowledgement(); !ok || acknowledgement.BlockedScopes != 9007199254740993 || acknowledgement.Report != "/report" {
		t.Fatalf("acknowledgement: %+v", acknowledgement)
	}
	if freeForm, ok := details[2].AsFreeFormMetadata(); !ok || freeForm["kind"] != "recovery" {
		t.Fatalf("free-form metadata: %+v", freeForm)
	}
	if _, ok := details[2].AsQuotaRefusal(); ok {
		t.Fatal("a future reason appeared as a quota refusal")
	}
	zero, ok := details[3].AsQuotaRefusal()
	if !ok || zero.Admissible != 0 || zero.Scopes == nil || len(*zero.Scopes) != 1 || (*zero.Scopes)[0].Limit != 0 {
		t.Fatalf("explicit zero quota was lost: %+v", zero)
	}
}

func TestMalformedQuotaMetadataKeepsTheTypedError(t *testing.T) {
	const body = `{"error":{"code":409,"message":"conflict","requestId":"quota-conflict","details":[
		{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"cores","requested":12}},
		{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"cores","requested":12,"admissible":null}},
		{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"cores","requested":12,"admissible":-1}},
		{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"cores","requested":12,"admissible":0,
		 "scopes":[{"scope":"project","targetId":"demo","limit":0,"used":0}]}},
		{"reason":"QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED","metadata":{"dimension":"cores","report":"/report"}},
		{"reason":"QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED","metadata":{"dimension":"cores","blockedScopes":null,"report":"/report"}},
		{"reason":"QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED","metadata":{"dimension":"cores","blockedScopes":-1,"report":"/report"}},
		{"reason":"QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED","metadata":{"dimension":"cores","blockedScopes":0,"report":"/report"}}
	]}}`
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusConflict, body), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != 409 ||
		apiErr.RequestID != "quota-conflict" || string(apiErr.Body) != body || !apiErr.HasReason("QUOTA_EXCEEDED") {
		t.Fatalf("expected an intact quota conflict, got %v", err)
	}
	details := apiErr.StructuredDetails()
	if len(details) != 8 {
		t.Fatalf("got %d structured details, want 8", len(details))
	}
	for i, detail := range details[:7] {
		if _, ok := detail.AsQuotaRefusal(); ok {
			t.Errorf("detail %d appeared as a usable quota refusal", i)
		}
		if _, ok := detail.AsQuotaEnforcementAcknowledgement(); ok {
			t.Errorf("detail %d appeared as a usable acknowledgement", i)
		}
	}
	if acknowledgement, ok := details[7].AsQuotaEnforcementAcknowledgement(); !ok || acknowledgement.BlockedScopes != 0 {
		t.Fatalf("the explicit zero was lost: %+v", acknowledgement)
	}
}

func TestOptionalBodyCanBeOmitted(t *testing.T) {
	id := uuid.New()
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil && req.Body != http.NoBody {
			defer req.Body.Close()
			t.Error("the SDK sent a body for an omitted optional request")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"` + id.String() + `","signing_secret":"fixture-secret",` +
				`"secret_version":2,"previous_secret_expires_at":"2026-12-07T10:00:00Z","rotated_at":"2026-12-06T10:00:00Z"}`)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := client.RotateWebhookSubscriptionSecret(t.Context(), id, nil)
	if err != nil || rotated.SecretVersion != 2 {
		t.Fatalf("rotation version = %d, %v", rotated.SecretVersion, err)
	}
}

func TestUnexpectedDownloadStatusKeepsCredentialOutOfTheError(t *testing.T) {
	const payload = `{"message":"synthetic-credential-value"}`
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader(payload))}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	data, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	var apiError *k0rdent.APIError
	if data != nil || !errors.As(err, &apiError) || apiError.StatusCode != http.StatusAccepted ||
		len(apiError.Body) != 0 || strings.Contains(err.Error(), "synthetic-credential-value") {
		t.Fatal("unexpected kubeconfig response did not produce a safe typed error")
	}
}

func TestKubeconfigDownloadFailureOmitsResponseBody(t *testing.T) {
	const credential = "Bearer synthetic-credential-value"
	for _, status := range []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict, http.StatusGone,
		http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			wantID := fmt.Sprintf("body-request-%d", status)
			transport := transportFunc(func(*http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"error":{"code":%d,"message":%q,"requestId":%q}}`, status, credential, wantID)
				reply := sdkJSONReply(status, body)
				reply.Header.Set("X-Request-Id", "header-request")
				return reply, nil
			})
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second},
				k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			data, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
			var apiErr *k0rdent.APIError
			if data != nil || !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Code != status {
				t.Fatalf("download returned %d bytes and %v", len(data), err)
			}
			if len(apiErr.Body) != 0 || apiErr.Message != "" || apiErr.RequestID != wantID || strings.Contains(err.Error(), credential) {
				t.Fatalf("error retained response body data or lost its request id: %v", err)
			}
		})
	}
}

func TestKubeconfigDownloadFailureIgnoresTextOutsideErrorSchema(t *testing.T) {
	const credential = "synthetic-credential-value"
	for name, body := range map[string]string{
		"plain text":           credential,
		"gateway envelope":     `{"message":"` + credential + `","requestId":"body-request"}`,
		"missing code":         `{"error":{"message":"` + credential + `","requestId":"body-request"}}`,
		"missing message":      `{"error":{"code":400,"requestId":"body-request"}}`,
		"wrong request id":     `{"error":{"code":400,"message":"` + credential + `","requestId":42}}`,
		"trailing text":        `{"error":{"code":400,"message":"safe","requestId":"body-request"}} ` + credential,
		"second JSON value":    `{"error":{"code":400,"message":"safe","requestId":"body-request"}} {}`,
		"request id at root":   `{"error":{"code":400,"message":"` + credential + `"},"requestId":"body-request"}`,
		"request id in detail": `{"error":{"code":400,"message":"` + credential + `","details":[{"requestId":"body-request"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			transport := transportFunc(func(*http.Request) (*http.Response, error) {
				reply := sdkJSONReply(http.StatusBadRequest, body)
				reply.Header.Set("X-Request-Id", "header-request")
				return reply, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			data, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
			var apiErr *k0rdent.APIError
			if data != nil || !errors.As(err, &apiErr) || apiErr.RequestID != "header-request" {
				t.Fatalf("download returned %d bytes and %v, want the header request id", len(data), err)
			}
			if len(apiErr.Body) != 0 || apiErr.Message != "" || strings.Contains(err.Error(), credential) ||
				strings.Contains(err.Error(), "body-request") {
				t.Fatalf("error retained response body data: %v", err)
			}
		})
	}
}

func TestKubeconfigDownloadFailureBoundsErrorSchemaParsing(t *testing.T) {
	body := fmt.Sprintf(`{"error":{"code":500,"message":%q,"requestId":"body-request"}}`, strings.Repeat("x", 1<<20))
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		reply := sdkJSONReply(http.StatusInternalServerError, body)
		reply.Header.Set("X-Request-Id", "header-request")
		return reply, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	data, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	var apiErr *k0rdent.APIError
	if data != nil || !errors.As(err, &apiErr) || !errors.Is(err, behavior.ErrResponseBodyLimit) ||
		apiErr.RequestID != "header-request" || len(apiErr.Body) != 0 || strings.Contains(err.Error(), "body-request") {
		t.Fatalf("oversized error returned %d bytes and %v", len(data), err)
	}
}

func TestDeleteNetworkKeepsTheResponseFromOneWrite(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests int
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Method != http.MethodDelete || !strings.HasSuffix(req.URL.Path, "/networks/temporary") {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"X-Request-Id": {"delete-request"}},
					Body:       http.NoBody,
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			err = client.DeleteNetwork(t.Context(), "us-texas-1", "demo", "temporary")
			if requests != 1 {
				t.Fatalf("delete made %d requests", requests)
			}
			if status == http.StatusNoContent {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.RequestID != "delete-request" || apiErr.Operation != "deleteNetwork" {
				t.Fatalf("delete returned %v", err)
			}
		})
	}
}

func TestKubeconfigDownloadAcceptsAConfigAcrossMediaTypes(t *testing.T) {
	const payload = "kind: Config\napiVersion: v1\n"
	for _, mediaType := range []string{"application/octet-stream", "application/yaml; charset=utf-8", "application/x-yaml", "text/yaml", "text/x-yaml", "text/plain; charset=utf-8", "application/json", "text/html", "broken;", ""} {
		name := mediaType
		if name == "" {
			name = "missing content type"
		}
		t.Run(name, func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/clusters/example/kubeconfig") {
					t.Fatalf("unexpected download request: %s %s", req.Method, req.URL.Path)
				}
				header := make(http.Header)
				if mediaType != "" {
					header.Set("Content-Type", mediaType)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(payload)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			body, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
			if err != nil || string(body) != payload {
				t.Fatalf("unexpected kubeconfig download: %v", err)
			}
		})
	}
}

func TestKubeconfigDownloadRejectsInvalidFallbackBodies(t *testing.T) {
	const private = "synthetic-response-secret"
	for _, test := range []struct {
		name, contentType, body string
	}{
		{"plain-text JSON", "text/plain; charset=utf-8", `{"error":{"message":"` + private + `"}}`},
		{"mislabeled HTML", "text/html", `<html>` + private + `</html>`},
		{"missing content type", "", private},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				header := http.Header{"X-Request-Id": {"download-error"}}
				if test.contentType != "" {
					header.Set("Content-Type", test.contentType)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(test.body)),
				}, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			body, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
			var apiErr *k0rdent.APIError
			if body != nil || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK ||
				apiErr.RequestID != "download-error" || apiErr.Message == "" {
				t.Fatalf("invalid kubeconfig returned %q, %v", body, err)
			}
			if len(apiErr.Body) != 0 || strings.Contains(err.Error(), private) {
				t.Fatal("rejected body reached the error")
			}
		})
	}
}

func TestKubeconfigDownloadEnforcesSizeLimit(t *testing.T) {
	const maxDownloadSize = 1 << 20
	for _, test := range []struct {
		name      string
		size      int
		wantError bool
	}{
		{name: "at the limit", size: maxDownloadSize},
		{name: "one byte over", size: maxDownloadSize + 1, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := strings.Repeat("a", test.size)
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second},
				k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/octet-stream"}},
						Body:       io.NopCloser(strings.NewReader(payload)),
					}, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			body, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
			if test.wantError {
				if body != nil || err == nil || !strings.Contains(err.Error(), "response body exceeds 1048576 byte limit") {
					t.Fatalf("oversized download returned %d bytes and %v", len(body), err)
				}
				return
			}
			if err != nil || string(body) != payload {
				t.Fatalf("download at the limit returned %d bytes and %v", len(body), err)
			}
		})
	}
}

func TestKubeconfigDownloadRejectsAJSONSuccess(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"not a kubeconfig"}}`)),
		}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	var apiErr *k0rdent.APIError
	if body != nil || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK {
		t.Fatalf("JSON download returned %q, %v", body, err)
	}
}

func TestKubeconfigDownloadRejectsAnEmptySuccess(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/octet-stream"}, "X-Request-Id": {"empty-download"}},
			Body:       http.NoBody,
		}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	var apiErr *k0rdent.APIError
	if body != nil || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK ||
		apiErr.Operation != "getClusterKubeconfig" || apiErr.RequestID != "empty-download" || len(apiErr.Body) != 0 {
		t.Fatalf("empty download returned %d bytes and error %v", len(body), err)
	}
}

func TestKubeconfigDownloadDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != http.MethodGet {
				t.Fatalf("kubeconfig requested with %s", req.Method)
			}
			if calls == 1 {
				reply := sdkJSONReply(http.StatusServiceUnavailable, `{"error":{"code":503,"message":"busy"}}`)
				reply.Header.Set("X-Request-ID", "kubeconfig-retry")
				return reply, nil
			}
			reply := sdkJSONReply(http.StatusOK, "<html>synthetic credential</html>")
			reply.Header.Set("Content-Type", "text/html")
			return reply, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		body, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
		var apiErr *k0rdent.APIError
		if calls != 1 || body != nil || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable ||
			apiErr.RequestID != "kubeconfig-retry" || len(apiErr.Body) != 0 || strings.Contains(err.Error(), "busy") {
			t.Fatalf("kubeconfig returned a body of %d bytes and error %v after %d calls", len(body), err, calls)
		}
	})
}

func TestTokenGrantOptionsReachTheWire(t *testing.T) {
	scope := &k0rdent.ScopeNarrowing{Scope: new(k0rdent.ScopeNarrowingScope("project")), ScopeId: new("demo")}
	apiKeyGrant, err := sdk.NewAPIKeyGrant("fixture-key", scope)
	if err != nil {
		t.Fatal(err)
	}
	refreshGrant, err := sdk.NewRefreshTokenGrant(new("fixture-refresh"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		grant sdk.TokenGrant
		kind  string
		want  string
	}{
		{apiKeyGrant, "api_key", `{"grant_type":"api_key","api_key":"fixture-key","scope_narrowing":{"scope":"project","scopeId":"demo"}}`},
		{refreshGrant, "refresh_token", `{"grant_type":"refresh_token","refresh_token":"fixture-refresh"}`},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				var sent, want map[string]any
				if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(sent, want) {
					t.Fatal("grant options did not match the request body")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fixture-bearer","expires_in":900,"token_type":"Bearer"}`)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			token, err := client.MintToken(t.Context(), tt.grant)
			if err != nil || token.AccessToken == "" {
				t.Fatalf("mint returned no usable token: %v", err)
			}
		})
	}
}

func TestMintTokenRequiresAGrantBeforeSending(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("token request without a grant reached the transport")
		return nil, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	token, err := client.MintToken(t.Context(), sdk.TokenGrant{})
	var apiErr *k0rdent.APIError
	if token.AccessToken != "" || !errors.As(err, &apiErr) || apiErr.Operation != "mintToken" || apiErr.StatusCode != 0 {
		t.Fatalf("mint without a grant returned token %t and error %v", token.AccessToken != "", err)
	}
}

func TestMintTokenDoesNotRetryATransientFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		grant, err := sdk.NewAPIKeyGrant("synthetic-key", nil)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls != 1 || req.Method != http.MethodPost {
				t.Fatalf("unexpected token request %s on call %d", req.Method, calls)
			}
			reply := sdkJSONReply(http.StatusServiceUnavailable, `{"error":{"code":503,"message":"busy"}}`)
			reply.Header.Set("X-Request-ID", "mint-busy")
			return reply, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		token, err := client.MintToken(t.Context(), grant)
		var apiErr *k0rdent.APIError
		if calls != 1 || token.AccessToken != "" || !errors.As(err, &apiErr) ||
			apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.RequestID != "mint-busy" {
			t.Fatalf("mint returned a token = %t and error %v after %d calls", token.AccessToken != "", err, calls)
		}
	})
}

func TestUnexpectedTokenResponseKeepsCredentialOutOfTheError(t *testing.T) {
	const credential = "synthetic-minted-credential"
	grant, err := sdk.NewAPIKeyGrant("synthetic-api-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		status    int
		mediaType string
		payload   string
	}{
		{"status", http.StatusAccepted, "application/json", `{"message":"` + credential + `"}`},
		{"media type", http.StatusOK, "text/plain", `{"message":"` + credential + `"}`},
		{"invalid field", http.StatusOK, "application/json", `{"access_token":"` + credential + `","expires_in":"never"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := transportFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tt.status,
					Header:     http.Header{"Content-Type": {tt.mediaType}, "X-Request-Id": {"mint-request"}},
					Body:       io.NopCloser(strings.NewReader(tt.payload)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.MintToken(t.Context(), grant)
			var apiErr *k0rdent.APIError
			if result.AccessToken != "" || !errors.As(err, &apiErr) || apiErr.StatusCode != tt.status ||
				apiErr.RequestID != "mint-request" || apiErr.Operation != "mintToken" {
				t.Fatal("unexpected token response did not preserve HTTP metadata in a typed error")
			}
			if len(apiErr.Body) != 0 || strings.Contains(err.Error(), credential) {
				t.Fatal("error includes the minted credential")
			}
		})
	}
}

func TestExplicitTokenMintKeepsSanitizedFailureReason(t *testing.T) {
	const credential = "synthetic-minted-credential"
	jsonGrant, err := sdk.NewAPIKeyGrant("synthetic-api-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	formGrant := k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new("synthetic-refresh-token")}
	for _, test := range []struct {
		name       string
		body       string
		wantReason string
	}{
		{"truncated JSON", `{"access_token":"` + credential + `"`, "unexpected end of JSON input"},
		{"missing access token", `{"expires_in":900,"token_type":"Bearer","refresh_token":"` + credential + `"}`, "token endpoint returned no access_token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, grant := range []struct {
				name string
				call func(context.Context, *sdk.Client) error
			}{
				{"JSON", func(ctx context.Context, client *sdk.Client) error {
					_, err := client.MintToken(ctx, jsonGrant)
					return err
				}},
				{"form", func(ctx context.Context, client *sdk.Client) error {
					_, err := client.MintTokenWithFormData(ctx, formGrant)
					return err
				}},
			} {
				t.Run(grant.name, func(t *testing.T) {
					client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"invalid-mint"}},
							Body:       io.NopCloser(strings.NewReader(test.body)),
						}, nil
					})))
					if err != nil {
						t.Fatal(err)
					}
					err = grant.call(t.Context(), client)
					var apiErr *k0rdent.APIError
					if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || apiErr.RequestID != "invalid-mint" ||
						apiErr.Operation != "mintToken" || !strings.Contains(apiErr.Message, test.wantReason) {
						t.Fatalf("explicit mint error = %v, typed message = %q, want reason %q", err, apiErr.Message, test.wantReason)
					}
					if len(apiErr.Body) != 0 || strings.Contains(err.Error(), credential) {
						t.Fatal("explicit mint error exposed response credentials")
					}
				})
			}
		})
	}
}

func TestExplicitTokenMintRejectsAnUnusableBearer(t *testing.T) {
	const credential = "fixture-credentials"
	grant, err := sdk.NewAPIKeyGrant("fixture-api-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	form := k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new("fixture-refresh-token")}
	for _, tt := range []struct{ name, payload string }{
		{"missing access token", `{"expires_in":900,"token_type":"Bearer","refresh_token":"` + credential + `"}`},
		{"invalid access token", `{"access_token":"` + credential + ` invalid","expires_in":900,"token_type":"Bearer"}`},
		{"missing lifetime", `{"access_token":"` + credential + `","token_type":"Bearer"}`},
		{"unsupported token type", `{"access_token":"` + credential + `","expires_in":900,"token_type":"Other"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := transportFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"invalid-mint"}},
					Body:       io.NopCloser(strings.NewReader(tt.payload)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.MintToken(t.Context(), grant)
			checkRejectedBearer(t, result, err, credential)
			result, err = client.MintTokenWithFormData(t.Context(), form)
			checkRejectedBearer(t, result, err, credential)
		})
	}
}

func TestSDKFormTokenMintUsesPostAndRequiresStatusOK(t *testing.T) {
	const token = "fixture-refresh-token"
	const minted = "fixture-access-token"
	grant := k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new(token)}
	for _, status := range []int{http.StatusOK, http.StatusCreated} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests int
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Method != http.MethodPost || req.URL.Path != "/v1/regions/global/auth/token" ||
					req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Fatalf("unexpected form mint request %s %s", req.Method, req.URL.Path)
				}
				defer req.Body.Close()
				if parseErr := req.ParseForm(); parseErr != nil || req.PostForm.Get("grant_type") != "refresh_token" || req.PostForm.Get("refresh_token") != token {
					t.Fatal("form mint omitted grant fields")
				}
				return sdkJSONReply(status, `{"access_token":"`+minted+`","expires_in":60,"token_type":"Bearer"}`), nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.MintTokenWithFormData(t.Context(), grant)
			if requests != 1 {
				t.Fatalf("form mint made %d requests", requests)
			}
			if status == http.StatusOK {
				if err != nil || result.AccessToken != minted {
					t.Fatalf("form mint returned no usable bearer: %v", err)
				}
				return
			}
			var apiErr *k0rdent.APIError
			if result.AccessToken != "" || !errors.As(err, &apiErr) || apiErr.StatusCode != status ||
				len(apiErr.Body) != 0 || strings.Contains(err.Error(), minted) {
				t.Fatal("unexpected form mint status did not produce a safe API error")
			}
		})
	}
}

func TestSDKFormTokenMintKeepsTheOAuthErrorCode(t *testing.T) {
	const private = "synthetic-form-secret"
	grant := k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new(private)}
	for _, tt := range []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, "invalid_grant"},
		{http.StatusUnauthorized, "invalid_client"},
		{http.StatusServiceUnavailable, "temporarily_unavailable"},
	} {
		t.Run(tt.code, func(t *testing.T) {
			requests := 0
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{Retries: 2, AttemptTimeout: time.Second},
				k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					defer req.Body.Close()
					reply := sdkJSONReply(tt.status, `{"error":"`+tt.code+`","error_description":"`+private+`"}`)
					reply.Header.Set("X-Request-Id", "form-mint")
					reply.Header.Set("Retry-After", "1")
					return reply, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			token, err := client.MintTokenWithFormData(t.Context(), grant)
			var failure *k0rdent.APIError
			if requests != 1 || token.AccessToken != "" || !errors.As(err, &failure) || failure.Operation != "mintToken" ||
				failure.StatusCode != tt.status || failure.RequestID != "form-mint" || failure.Envelope != k0rdent.EnvelopeOAuth ||
				!failure.HasReason(tt.code) || failure.Header.Get("Retry-After") != "1" {
				t.Fatal("form mint did not preserve the OAuth code and HTTP metadata after one request")
			}
			if strings.Contains(err.Error(), private) || failure.Message != "" || strings.Contains(string(failure.Body), private) {
				t.Fatal("form mint error included an untrusted description")
			}
		})
	}
}

func TestSDKFakeFormMintReportsFeatureOff(t *testing.T) {
	transport, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	client, err := sdk.New(transport.Endpoint(), k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	id, secret := transport.ServiceAccount()
	for _, tt := range []struct {
		grant  k0rdent.MintTokenFormdataRequestBody
		status int
		code   string
	}{
		{k0rdent.MintTokenFormdataRequestBody{GrantType: "client_credentials", ClientId: &id, ClientSecret: &secret}, http.StatusBadRequest, "unsupported_grant_type"},
		{k0rdent.MintTokenFormdataRequestBody{GrantType: "authorization_code", Code: new("fixture-code"), RedirectUri: new("https://client.test/callback")}, http.StatusUnauthorized, "invalid_client"},
		{k0rdent.MintTokenFormdataRequestBody{GrantType: "refresh_token", RefreshToken: new("fixture-refresh-token")}, http.StatusUnauthorized, "invalid_client"},
	} {
		t.Run(string(tt.grant.GrantType), func(t *testing.T) {
			token, err := client.MintTokenWithFormData(t.Context(), tt.grant)
			var failure *k0rdent.APIError
			if token.AccessToken != "" || !errors.As(err, &failure) || failure.StatusCode != tt.status ||
				failure.Envelope != k0rdent.EnvelopeOAuth || !failure.HasReason(tt.code) {
				t.Fatalf("disabled form grant did not return the expected OAuth error: %v", err)
			}
		})
	}
}

func checkRejectedBearer(t *testing.T, result sdk.TokenResponse, err error, credential string) {
	t.Helper()
	var apiErr *k0rdent.APIError
	if result.AccessToken != "" || result.RefreshToken != nil || !errors.Is(err, k0rdent.ErrTokenMint) ||
		!errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || apiErr.RequestID != "invalid-mint" || apiErr.Operation != "mintToken" {
		t.Fatal("mint did not reject the bearer with a typed error and usable metadata")
	}
	if len(apiErr.Body) != 0 || strings.Contains(err.Error(), credential) {
		t.Fatal("error includes the rejected credential")
	}
}

func TestUnexpectedAutomaticMintKeepsCredentialOutOfTheError(t *testing.T) {
	const credential = "synthetic-minted-credential"
	var requests int
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"mint-request"}},
			Body:       io.NopCloser(strings.NewReader(`{"message":"` + credential + `"}`)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport),
		k0rdent.WithCredential(k0rdent.NewAPIKeyCredential("synthetic-api-key", nil)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
	var apiErr *k0rdent.APIError
	if requests != 1 || !errors.Is(err, k0rdent.ErrTokenMint) || !errors.As(err, &apiErr) ||
		apiErr.StatusCode != http.StatusAccepted || apiErr.RequestID != "mint-request" || apiErr.Operation != "mintToken" {
		t.Fatal("failed automatic mint did not stop the request and preserve HTTP metadata")
	}
	if len(apiErr.Body) != 0 || strings.Contains(err.Error(), credential) {
		t.Fatal("error includes the minted credential")
	}
}

func TestSDKAutomaticMintKeepsMetadataOnAnInvalidSuccess(t *testing.T) {
	const bearer = "synthetic-mint-credential"
	const validBody = `{"access_token":"` + bearer + `","expires_in":900,"token_type":"Bearer"}`
	for _, test := range []struct {
		name      string
		mediaType string
		body      io.Reader
		cause     error
	}{
		{"empty JSON", "application/json", strings.NewReader(""), nil},
		{"unexpected media type", "text/not-json", strings.NewReader(validBody), nil},
		{"unrepresentable lifetime", "application/json", strings.NewReader(`{"access_token":"` + bearer + `","expires_in":9223372037,"token_type":"Bearer"}`), nil},
		{"interrupted response", "application/json", iotest.ErrReader(io.ErrUnexpectedEOF), io.ErrUnexpectedEOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodPost || calls != 1 {
					return nil, errors.New("the client sent another request after a failed mint")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {test.mediaType}, "X-Request-Id": {"invalid-mint"}},
					Body:       io.NopCloser(test.body),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport),
				k0rdent.WithCredential(k0rdent.NewAPIKeyCredential("synthetic-api-key", nil)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
			var apiErr *k0rdent.APIError
			if calls != 1 || !errors.Is(err, k0rdent.ErrTokenMint) || !errors.As(err, &apiErr) ||
				apiErr.StatusCode != http.StatusOK || apiErr.RequestID != "invalid-mint" || apiErr.Operation != "mintToken" {
				t.Fatalf("automatic mint returned %v after %d requests", err, calls)
			}
			if len(apiErr.Body) != 0 || strings.Contains(err.Error(), bearer) || test.cause != nil && !errors.Is(err, test.cause) {
				t.Fatal("mint error exposed credential data or lost the transport cause")
			}
		})
	}
}

func TestDownloadRejectsAnHTMLSuccessResponse(t *testing.T) {
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("<html>gateway</html>")),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	data, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	var apiError *k0rdent.APIError
	if data != nil || !errors.As(err, &apiError) || apiError.StatusCode != http.StatusOK {
		t.Fatalf("HTML download returned %q, %v", data, err)
	}
}

func TestInterruptedDownloadKeepsResponseMetadata(t *testing.T) {
	const credential = "synthetic-credential-fragment"
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/octet-stream"},
				"X-Request-Id": {"download-request"},
			},
			Body: io.NopCloser(io.MultiReader(strings.NewReader(credential), iotest.ErrReader(io.ErrUnexpectedEOF))),
		}, nil
	})
	client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second}, k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	data, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	var apiErr *k0rdent.APIError
	if data != nil || !errors.As(err, &apiErr) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("interrupted download returned %d bytes, %v", len(data), err)
	}
	if apiErr.StatusCode != http.StatusOK || apiErr.RequestID != "download-request" || apiErr.Operation != "getClusterKubeconfig" {
		t.Fatalf("lost response metadata: %+v", apiErr)
	}
	if len(apiErr.Body) != 0 || strings.Contains(err.Error(), credential) {
		t.Fatal("error includes the partially downloaded credential")
	}
}

func TestReadRetainsServiceFailureWhenNextResponseBreaks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests int
		transport := transportFunc(func(*http.Request) (*http.Response, error) {
			requests++
			if requests == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"message":"busy","requestId":"first-request"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
			}, nil
		})
		policy := sdk.RetryPolicy{Retries: 1, AttemptTimeout: time.Second}
		client, err := sdk.NewWithRetryPolicy("https://example.test", policy, k0rdent.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		cluster, err := client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
		var apiErr *k0rdent.APIError
		if requests != 2 || cluster.Id != "" || !errors.Is(err, io.ErrUnexpectedEOF) || !errors.As(err, &apiErr) {
			t.Fatalf("read returned %q after %d attempts, %v", cluster.Id, requests, err)
		}
		if apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.RequestID != "first-request" || apiErr.Code != 503 {
			t.Fatalf("lost prior service error: %+v", apiErr)
		}
	})
}

func TestAllClusterTypesPreservesOffsetAndLegacyPageSizeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, query, body string
		params            k0rdent.ListClusterTypesParams
		status            int
	}{
		{"offset", "limit=1&offset=2", `{"clusterTypes":[{"id":"last"}],"offset":2,"limit":1,"totalCount":3}`,
			k0rdent.ListClusterTypesParams{Offset: new(k0rdent.Offset(2)), Limit: new(k0rdent.Limit(1))}, http.StatusOK},
		{"zero legacy size", "offset=0", `{"clusterTypes":[{"id":"last"}],"offset":0,"limit":50,"totalCount":1}`,
			k0rdent.ListClusterTypesParams{PageSize: new(0)}, http.StatusOK},
		{"largest size before conversion", "limit=2147483647&offset=0", `{"error":{"code":422,"message":"limit outside the service range"}}`,
			k0rdent.ListClusterTypesParams{PageSize: new(int(math.MaxInt32))}, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries []string
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				queries = append(queries, req.URL.Query().Encode())
				if len(queries) != 1 {
					t.Fatalf("sent another request after the final response: %v", queries)
				}
				return sdkJSONReply(tc.status, tc.body), nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var seen int
			for item, err := range client.AllClusterTypes(t.Context(), "us-texas-1", &tc.params) {
				seen++
				if tc.status == http.StatusOK {
					if err != nil || item.Id == nil || *item.Id != "last" {
						t.Fatalf("list yielded %+v, %v", item, err)
					}
				} else {
					var failure *k0rdent.APIError
					if !errors.As(err, &failure) || failure.StatusCode != tc.status {
						t.Fatalf("list returned %v, want service status %d", err, tc.status)
					}
				}
			}
			if seen != 1 || !slices.Equal(queries, []string{tc.query}) {
				t.Fatalf("list yielded %d times and sent %v, want one result and %q", seen, queries, tc.query)
			}
		})
	}
}

func TestQuotaFakeChecksEmptyAndRefusedViewsAgainstTheContract(t *testing.T) {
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
	view, err := client.GetTenantQuota(t.Context(), "org-empty")
	if err != nil || view.Dimensions == nil || len(view.Dimensions) != 0 {
		t.Fatalf("empty organization returned %+v, %v", view, err)
	}
	view, err = client.GetTenantQuota(t.Context(), "org-unknown")
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if view.Dimensions != nil || view.Profile != nil || !ok || failure.StatusCode != http.StatusForbidden || failure.RequestID == "" {
		t.Fatalf("unknown organization returned %+v, %v", view, err)
	}
	view, err = client.GetProjectQuota(t.Context(), "org-demo", "missing-project")
	if view.Dimensions != nil || view.Profile != nil || !errors.Is(err, k0rdent.ErrNotFound) {
		t.Fatalf("missing project returned %+v, %v", view, err)
	}
}

func TestSDKFormTokenMintLeavesAnUnknownOAuthErrorUnclassified(t *testing.T) {
	const code = "unrecognized-code"
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		return sdkJSONReply(http.StatusBadRequest, `{"error":"`+code+`"}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	token, err := client.MintTokenWithFormData(t.Context(), k0rdent.MintTokenFormdataRequestBody{
		GrantType: "refresh_token", RefreshToken: new("fixture-token"),
	})
	var failure *k0rdent.APIError
	if token.AccessToken != "" || !errors.As(err, &failure) || failure.StatusCode != http.StatusBadRequest ||
		failure.Envelope != k0rdent.EnvelopeNone || failure.Reason != "" {
		t.Fatalf("unknown OAuth code returned %v", err)
	}
}
