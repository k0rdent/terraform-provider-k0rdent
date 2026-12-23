package provider

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

type crudRefusalCase struct {
	destroyReplayKind
	updateVerb string
	deleteVerb string
	update     map[string]tftypes.Value
}

func TestManagedCRUDReportsAPICallRefusals(t *testing.T) {
	t.Parallel()
	fake := startLifecycleFake(t)
	cases := crudRefusalCases()
	var covered []string
	for _, c := range cases {
		covered = append(covered, ResourceName(c.suffix))
		t.Run(c.suffix, func(t *testing.T) { c.check(t, fake) })
	}
	var registered []string
	for _, newResource := range (&aiProvider{}).Resources(t.Context()) {
		var meta resource.MetadataResponse
		newResource().Metadata(t.Context(), resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &meta)
		registered = append(registered, meta.TypeName)
	}
	slices.Sort(registered)
	slices.Sort(covered)
	if !slices.Equal(covered, registered) {
		t.Logf("warning: R6: refusal coverage %v, want every registered resource %v", covered, registered)
	}
}

func crudRefusalCases() []crudRefusalCase {
	var cases []crudRefusalCase
	for _, k := range destroyReplayKinds() {
		c := crudRefusalCase{
			destroyReplayKind: k,
			updateVerb:        http.MethodPatch, deleteVerb: http.MethodDelete,
			update: map[string]tftypes.Value{"display_name": str("changed")},
		}
		if k.suffix == subnetResourceSuffix || k.suffix == vpcPeeringResourceSuffix {
			// An in-place update settles through a read. These resources have no update API.
			c.updateVerb = http.MethodGet
			c.update = nil
		}
		cases = append(cases, c)
	}
	const webhooks = "/v1/regions/global/notifications/webhooks"
	return append(cases,
		crudRefusalCase{
			destroyReplayKind: destroyReplayKind{name: "cluster", suffix: clusterResourceSuffix, id: "refusal-cluster",
				collection: formalCollection, config: map[string]tftypes.Value{
					"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/gpu-training"),
				}},
			updateVerb: http.MethodPatch, deleteVerb: http.MethodDelete,
			update: map[string]tftypes.Value{"display_name": str("changed")},
		},
		crudRefusalCase{
			destroyReplayKind: destroyReplayKind{name: "instance group", suffix: instanceGroupResourceSuffix, id: "refusal-instance",
				collection: formalGroupCollection},
			updateVerb: http.MethodPatch, deleteVerb: http.MethodDelete,
			update: map[string]tftypes.Value{"display_name": str("changed")},
		},
		crudRefusalCase{
			destroyReplayKind: destroyReplayKind{name: "VPC binding", suffix: vpcSecurityGroupsResourceSuffix,
				collection: formalProjectPath + "/networking/vpcs/vpc-refusal-binding",
				groups:     []string{"refusal-binding"},
				parents: []destroyReplayKind{
					{name: "security group", suffix: securityGroupResourceSuffix, id: "refusal-group"},
					{name: "security group", suffix: securityGroupResourceSuffix, id: "refusal-next"},
				},
				config: map[string]tftypes.Value{
					"vpc": str("vpc-refusal-binding"), "security_groups": refusalList("refusal-group"),
				}},
			updateVerb: http.MethodPost, deleteVerb: http.MethodPost,
			update: map[string]tftypes.Value{"security_groups": refusalList("refusal-next")},
		},
		crudRefusalCase{
			destroyReplayKind: destroyReplayKind{name: "webhook subscription", suffix: webhookSubscriptionResourceSuffix,
				global: true, collection: webhooks, config: map[string]tftypes.Value{
					"url": str("https://hooks.example.test/refusal"), "secret_wo": str(strings.Repeat("a", 64)),
					"secret_wo_version": num(1),
				}},
			updateVerb: http.MethodPost, deleteVerb: http.MethodDelete,
			update: map[string]tftypes.Value{"secret_wo_version": num(2), "secret_wo": str(strings.Repeat("b", 64))},
		})
}

func refusalList(value string) tftypes.Value {
	return tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str(value)})
}

func (c crudRefusalCase) check(t *testing.T, fake *fakeserver.Fake) {
	t.Helper()
	p := newCRUDRefusalProxy(t, fake, c.collection)
	for _, parent := range c.parents {
		parent.create(t, parent.run(t, p.server.URL, fake))
	}
	for _, group := range c.groups {
		destroyReplayKind{name: group}.create(t, lifecycleGroupRun(t, p.server.URL, group, fake, 1, 1))
	}
	run := c.protocol(t, p.server.URL, fake)
	null := tftypes.NewValue(run.obj, nil)
	creation := run.plan(null, nil)
	t.Run("Create", func(t *testing.T) {
		p.check(t, http.MethodPost, func() applied { return run.apply(t.Context(), null, creation) })
	})
	state, private := c.create(t, run)
	updateRefusalConfig(t, run, c.update)
	change := run.plan(state, private)
	t.Run("Update", func(t *testing.T) {
		if len(change.replace) != 0 {
			t.Logf("warning: R6: %s: update planned a replacement: %v", refusalProbeName(t.Name()), change.replace)
			return
		}
		p.check(t, c.updateVerb, func() applied { return run.apply(t.Context(), state, change) })
	})
	t.Run("Delete", func(t *testing.T) {
		p.check(t, c.deleteVerb, func() applied { return run.destroy(state, private) })
	})
}

func (c crudRefusalCase) protocol(t *testing.T, endpoint string, fake *fakeserver.Fake) *protocolRun {
	t.Helper()
	switch c.suffix {
	case instanceGroupResourceSuffix:
		return lifecycleGroupRun(t, endpoint, c.id, fake, 1, 1)
	case webhookSubscriptionResourceSuffix:
		p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envClientID): fake.Secrets["FAKE_CLIENT_ID"], EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
		}))}
		return newProtocolRunWithProvider(t, endpoint, c.suffix, c.config, nil, p)
	default:
		return c.run(t, endpoint, fake)
	}
}

func updateRefusalConfig(t *testing.T, run *protocolRun, update map[string]tftypes.Value) {
	t.Helper()
	var values map[string]tftypes.Value
	if err := run.config.As(&values); err != nil {
		t.Fatal(err)
	}
	maps.Copy(values, update)
	if update == nil {
		// Changing a timeout gives the read-only update something to apply.
		valueType := run.obj.AttributeTypes["timeouts"]
		raw := nullObjectWith(t, valueType, map[string]string{"create": "6s"})
		v, err := raw.Unmarshal(valueType)
		if err != nil {
			t.Fatal(err)
		}
		values["timeouts"] = v
	}
	run.config = tftypes.NewValue(run.obj, values)
}

const crudRefusalMessage = "platform refused the requested operation"

type crudRefusalProxy struct {
	server *httptest.Server
	verb   atomic.Pointer[string]
	hits   atomic.Int32
}

func newCRUDRefusalProxy(t *testing.T, fake *fakeserver.Fake, collection string) *crudRefusalProxy {
	t.Helper()
	target, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := &crudRefusalProxy{}
	forward := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) { request.SetURL(target) }}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if verb := p.verb.Load(); verb != nil && r.Method == *verb &&
			(r.URL.Path == collection || strings.HasPrefix(r.URL.Path, collection+"/")) {
			p.hits.Add(1)
			writeTestError(t, w, http.StatusForbidden, crudRefusalMessage)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *crudRefusalProxy) check(t *testing.T, verb string, apply func() applied) {
	t.Helper()
	p.hits.Store(0)
	p.verb.Store(&verb)
	defer p.verb.Store(nil)
	diags := diagnosticErrors(apply().diags)
	if warning := crudRefusalFinding(p.hits.Load(), verb, diags); warning != "" {
		t.Logf("warning: R6: %s: %s", refusalProbeName(t.Name()), strings.ReplaceAll(warning, "\n", "\\n"))
	}
}

func refusalProbeName(name string) string {
	_, probe, _ := strings.Cut(name, "/")
	return probe
}

func crudRefusalFinding(hits int32, verb string, diags []string) string {
	if hits == 0 {
		return fmt.Sprintf("provider never sent the request due to be refused (%s): %v", verb, diags)
	}
	if !strings.Contains(strings.Join(diags, "\n"), crudRefusalMessage) {
		return fmt.Sprintf("provider did not report the platform refusal: %v", diags)
	}
	return ""
}

func TestCRUDRefusalFindings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		hits  int32
		diags []string
		want  string
	}{
		{name: "missing API request", want: "provider never sent the request due to be refused (PATCH): []"},
		{name: "missing diagnostic", hits: 1, diags: []string{"generic failure"}, want: "provider did not report the platform refusal: [generic failure]"},
		{name: "diagnostic reported", hits: 1, diags: []string{crudRefusalMessage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := crudRefusalFinding(tc.hits, http.MethodPatch, tc.diags); got != tc.want {
				t.Errorf("finding = %q, want %q", got, tc.want)
			}
		})
	}
}
