package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

// A protocol client and a proxy for one resource collection. Setup and
// dependencies go straight to the local fake, outside the fault window.
type rootCase struct {
	t *testing.T
	crudRefusalCase
	*protocolRun
	fake           *fakeserver.Fake
	endpoint       string
	mu             sync.Mutex
	writes         int
	hits, accepted int
	objectPath     string
	rootFault
}
type rootFault struct {
	alter      func(map[string]any)
	receipt    func(map[string]any)
	afterWrite bool
	status     int
	message    string
	verb       string
	lose       bool
}

func eachManaged(t *testing.T, check func(*testing.T, *rootCase)) {
	cases := crudRefusalCases()
	var want, got []string
	for _, factory := range (&aiProvider{}).Resources(t.Context()) {
		var meta resource.MetadataResponse
		factory().Metadata(t.Context(), resource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &meta)
		want = append(want, meta.TypeName)
	}
	for _, c := range cases {
		got = append(got, ResourceName(c.suffix))
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("coverage %v, registered %v", got, want)
	}
	fake := startLifecycleFake(t)
	for _, c := range cases {
		t.Run(c.suffix, func(t *testing.T) {
			a := &rootCase{crudRefusalCase: c, fake: fake, t: t}
			s := httptest.NewServer(a)
			t.Cleanup(s.Close)
			a.endpoint = s.URL
			for _, parent := range c.parents {
				parent.create(t, parent.run(t, fake.URL, fake))
			}
			for _, group := range c.groups {
				destroyReplayKind{name: group}.create(t, lifecycleGroupRun(t, fake.URL, group, fake, 1, 1))
			}
			a.fresh()
			check(t, a)
		})
	}
}

func (a *rootCase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	call := formalRequest{r.Method, r.URL.RequestURI(), r.Header.Clone(), b}
	target := r.URL.Path == a.collection || strings.HasPrefix(r.URL.Path, a.collection+"/")
	if target {
		a.mu.Lock()
		defer a.mu.Unlock()
		if r.Method != "GET" {
			a.writes++
		}
		if a.status != 0 && (a.verb == "" || r.Method == a.verb) {
			a.hits++
			if a.status == 404 && a.suffix == webhookSubscriptionResourceSuffix {
				writeJSON(w, map[string]any{"subscriptions": []any{}})
			} else {
				message := a.message
				if message == "" {
					message = crudRefusalMessage
				}
				writeTestError(a.t, w, a.status, message)
			}
			return
		}
	}
	reply, err := (&formalProxy{fake: a.fake}).send(r.Context(), call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if target {
		if r.Method != "GET" && reply.status/100 == 2 {
			a.accepted++
			if a.receipt != nil {
				var row map[string]any
				if err := json.Unmarshal(reply.body, &row); err != nil {
					a.t.Errorf("decoding write response: %v", err)
				}
				a.receipt(row)
			}
		}
		if a.lose && r.Method != "GET" && reply.status/100 == 2 && a.hits == 0 {
			a.hits++
			writeTestError(a.t, w, 504, "lost reply")
			return
		}
		if err := a.modifyObservation(r, &reply); err != nil {
			a.t.Error(err)
			http.Error(w, err.Error(), 500)
			return
		}
	}
	reply.header.Del("Content-Length")
	if err := writeReply(w, reply); err != nil {
		a.t.Error(err)
	}
}

// Projects return the updated object in the PATCH response. Webhooks
// are read from a list. The other resources have an individual GET.
func (a *rootCase) modifyObservation(r *http.Request, reply *formalReply) error {
	if a.alter == nil || reply.status != 200 || a.afterWrite && a.writes == 0 {
		return nil
	}
	if r.Method != http.MethodGet && (a.suffix != projectResourceSuffix || r.Method != http.MethodPatch) {
		return nil
	}
	list := a.suffix == webhookSubscriptionResourceSuffix && r.URL.Path == a.collection
	if !list && r.URL.Path != a.objectPath {
		return nil
	}
	var row map[string]any
	if err := json.Unmarshal(reply.body, &row); err != nil {
		return err
	}
	if list {
		if entries, ok := row["subscriptions"].([]any); ok {
			for _, entry := range entries {
				item, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				if id, ok := item["id"].(string); ok && a.objectPath == a.collection+"/"+id {
					a.hits++
					a.alter(item)
				}
			}
		}
	} else {
		a.hits++
		a.alter(row)
	}
	body, err := json.Marshal(row)
	reply.body = body
	return err
}

func (a *rootCase) fresh() {
	a.protocolRun = a.protocol(a.t, a.endpoint, a.fake)
	if _, ok := a.obj.AttributeTypes["description"]; ok {
		updateRefusalConfig(a.t, a.protocolRun, map[string]tftypes.Value{"description": str("original")})
	}
}

func (a *rootCase) seed() applied {
	s, p := a.create(a.t, a.protocolRun)
	a.fresh()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.writes = 0
	a.objectPath = a.collection + "/" + a.id
	if a.suffix == webhookSubscriptionResourceSuffix {
		a.objectPath = a.collection + "/" + a.importID(applied{state: s})
	}
	if a.suffix == vpcSecurityGroupsResourceSuffix {
		a.objectPath = a.collection
	}
	return applied{state: s, private: p}
}

func (a *rootCase) change(s applied) protoPlan {
	updateRefusalConfig(a.t, a.protocolRun, a.update)
	p := a.plan(s.state, s.private)
	if len(p.replace) > 0 || s.state.Equal(p.state) {
		a.t.Fatal("expected in-place change")
	}
	return p
}

func rootFields(t *testing.T, v tftypes.Value) map[string]tftypes.Value {
	t.Helper()
	var m map[string]tftypes.Value
	if err := v.As(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func (a *rootCase) importID(s applied) string {
	fields := rootFields(a.t, s.state)
	get := func(k string) string {
		var v string
		if err := fields[k].As(&v); err != nil {
			a.t.Fatal(err)
		}
		return v
	}
	scope := formalRegion + "/" + formalProject + "/"
	switch a.suffix {
	case projectResourceSuffix:
		return get("organization_id") + "/" + get("id")
	case webhookSubscriptionResourceSuffix:
		return get("id")
	case subnetResourceSuffix:
		return scope + get("network") + "/" + get("id")
	case vpcPeeringResourceSuffix:
		return scope + get("vpc") + "/" + get("id")
	case vpcSecurityGroupsResourceSuffix:
		return scope + get("vpc")
	}
	return scope + get("id")
}

func TestRootImport(t *testing.T) {
	eachManaged(t, checkRootImport)
}

func checkRootImport(t *testing.T, a *rootCase) {
	t.Helper()
	s := a.seed()
	resp, err := a.ps.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{TypeName: a.typeName, ID: a.importID(s)})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnosticErrors(resp.Diagnostics)) > 0 || len(resp.ImportedResources) != 1 {
		t.Fatalf("import: %v %v", err, diagnosticErrors(resp.Diagnostics))
	}
	imp := resp.ImportedResources[0]
	got, _ := a.read(a.value(imp.State), imp.Private)
	// Import cannot infer local policy, timeouts, write-only versions or which pools were omitted.
	want, have := rootFields(t, s.state), rootFields(t, got)
	for _, k := range []string{"allow_replace", "timeouts", "secret_wo_version"} {
		delete(want, k)
		delete(have, k)
	}
	if a.suffix == instanceGroupResourceSuffix {
		pools := rootFields(t, have["node_pool"])
		if cp, ok := pools["control-plane"]; !ok || !rootFields(t, cp)["size"].Equal(num(1)) {
			t.Fatal("missing default control plane")
		}
		delete(pools, "control-plane")
		have["node_pool"] = tftypes.NewValue(have["node_pool"].Type(), pools)
	}
	for k, v := range want {
		if !v.Equal(have[k]) {
			t.Errorf("imported %s = %s, created %s", k, have[k], v)
		}
	}
}

func TestRootConvergence(t *testing.T) {
	eachManaged(t, checkRootConvergence)
}

func checkRootConvergence(t *testing.T, a *rootCase) {
	t.Helper()
	null := tftypes.NewValue(a.obj, nil)
	p := a.plan(null, nil)
	got := a.apply(t.Context(), null, p)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	conforms(t, p.state, got.state)
	s, private := a.read(got.state, got.private)
	change := a.change(applied{state: s, private: private})
	result := a.apply(t.Context(), s, change)
	if errs := diagnosticErrors(result.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	conforms(t, change.state, result.state)
	// Refresh from a fresh provider so list caches cannot hide a difference.
	config := a.config
	a.fresh()
	a.config = config
	current, priv := a.read(result.state, result.private)
	next := a.plan(current, priv)
	if len(next.replace) > 0 || !current.Equal(next.state) {
		diffs, err := current.Diff(next.state)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range diffs {
			t.Errorf("unnecessary change at %s: %v -> %v", d.Path, d.Value1, d.Value2)
		}
		if len(next.replace) > 0 {
			t.Errorf("unnecessary replacement: %v", next.replace)
		}
	}
}

func (a *rootCase) observe() (writes, hits int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.writes, a.hits
}

func (a *rootCase) fault(f rootFault) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rootFault = f
	a.writes, a.hits, a.accepted = 0, 0, 0
}

func (a *rootCase) drift() (string, tftypes.Value, func(map[string]any)) {
	switch a.suffix {
	case webhookSubscriptionResourceSuffix:
		return "is_active", tftypes.NewValue(tftypes.Bool, false), func(row map[string]any) { row["is_active"] = false }
	case vpcSecurityGroupsResourceSuffix:
		return "security_groups", refusalList("refusal-next"), func(row map[string]any) { row["securityGroups"] = []string{"refusal-next"} }
	}
	return "description", str("external"), func(row map[string]any) { row["description"] = "external" }
}

func TestRootRefresh(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		key, want, alter := a.drift()
		a.fault(rootFault{alter: alter})
		got, _ := a.read(s.state, s.private)
		if w, h := a.observe(); w != 0 || h == 0 {
			t.Fatalf("refresh writes %d injections %d", w, h)
		}
		if v := rootFields(t, got)[key]; !want.Equal(v) {
			t.Errorf("%s = %v, want %v", key, v, want)
		}
		if key == "description" {
			a.fault(rootFault{alter: func(row map[string]any) { row["description"] = "" }})
			cleared, _ := a.read(s.state, s.private)
			v := rootFields(t, cleared)[key]
			if !v.IsNull() && !str("").Equal(v) {
				t.Errorf("external clear hidden: %v", v)
			}
		}
	})
}

func TestRootConcurrentReadback(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		key, _, alter := a.drift()
		if a.suffix == vpcSecurityGroupsResourceSuffix {
			alter = func(row map[string]any) { row["securityGroups"] = []string{"refusal-group"} }
		}
		p := a.change(s)
		a.fault(rootFault{alter: alter, afterWrite: a.updateVerb != "GET"})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		got := a.apply(ctx, s.state, p)
		w, h := a.observe()
		if h == 0 {
			t.Fatalf("no readback after %d writes: %v", w, diagnosticErrors(got.diags))
		}
		if errs := diagnosticErrors(got.diags); len(errs) > 0 {
			if ctx.Err() != nil {
				t.Fatalf("timed out on %s drift: %v", key, errs)
			}
			t.Logf("refused %s drift: %v", key, errs)
			return
		}
		conforms(t, p.state, got.state)
	})
}

func TestRootIdentity(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		p := a.change(s)
		replace := func(row map[string]any) { row["uid"] = otherDeleteUID }
		if a.suffix == webhookSubscriptionResourceSuffix {
			replace = func(row map[string]any) { row["id"] = otherDeleteUID }
		}
		for _, op := range []string{"update", "destroy"} {
			a.fresh()
			if op == "update" {
				updateRefusalConfig(t, a.protocolRun, a.update)
			}
			a.fault(rootFault{alter: replace})
			if op == "update" {
				a.apply(t.Context(), s.state, p)
			} else {
				a.destroy(s.state, s.private)
			}
			w, h := a.observe()
			if w != 0 || h == 0 {
				t.Errorf("%s after replacement: %d writes, %d observations", op, w, h)
			}
		}
	})
}

func TestRootRedaction(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		p := a.change(s)
		a.ps = WrapProtocolServer(a.ps)
		const marker = "synthetic-protocol-marker-012345"
		a.fault(rootFault{status: 422, verb: a.updateVerb, message: "refused test edit\x1b[2J\r Bearer " + marker})
		got := a.apply(t.Context(), s.state, p)
		text := protocolDiagnosticText(got.diags)
		if _, h := a.observe(); h == 0 || !strings.Contains(text, "refused test edit") || len(diagnosticErrors(got.diags)) == 0 {
			t.Fatal("missing refusal")
		}
		if strings.Contains(text, marker) || strings.ContainsAny(text, "\x1b\r") {
			t.Error("diagnostic included a raw bearer or terminal control")
		}
	})
}

func TestRootGuidance(t *testing.T) {
	nextStep := regexp.MustCompile(`(?i)\b(ask|try|check|use|run|review|correct|grant|contact|retry|report|verify|inspect|refresh|apply again|needs [a-z-]+-viewer)\b`)
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		p := a.change(s)
		for _, status := range []int{403, 400} {
			a.fresh()
			updateRefusalConfig(t, a.protocolRun, a.update)
			a.fault(rootFault{status: status})
			got := a.apply(t.Context(), s.state, p)
			message := strings.Join(diagnosticErrors(got.diags), " ")
			if _, h := a.observe(); h == 0 {
				t.Fatal("refusal not exercised")
			}
			if !strings.Contains(message, crudRefusalMessage) || !strings.Contains(message, "req-123") || !nextStep.MatchString(message) {
				t.Errorf("%d missing cause, request ID or next step: %s", status, message)
			} else {
				t.Log(message)
			}
		}
	})
}

func TestRootLostDelete(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		a.fault(rootFault{lose: true})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		got := a.apply(ctx, s.state, protoPlan{state: tftypes.NewValue(a.obj, nil), private: s.private})
		w, h := a.observe()
		if h != 1 || w != 1 {
			t.Errorf("lost replies %d, writes %d, errors %v", h, w, diagnosticErrors(got.diags))
		}
		if errs := diagnosticErrors(got.diags); len(errs) > 0 {
			t.Log(errs)
			a.fresh()
			a.fault(rootFault{})
			if got.state.IsNull() {
				t.Fatal("lost reply discarded state on error")
			}
			got = a.destroy(got.state, got.private)
			if count, _ := a.observe(); count > 0 {
				t.Errorf("sent %d more writes after accepted destroy", count)
			}
		}
		if errs := diagnosticErrors(got.diags); len(errs) > 0 || !got.state.IsNull() {
			t.Errorf("destroy failed to converge: %v", errs)
		}
	})
}

// The final plan may resolve unknowns, but it cannot retract a known value.
func TestRootFinalPlan(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		attr := "display_name"
		switch a.suffix {
		case webhookSubscriptionResourceSuffix:
			attr = "secret_wo_version"
		case vpcSecurityGroupsResourceSuffix:
			attr = "security_groups"
		}
		orig := a.config
		if a.update == nil {
			// The only in-place change on subnets and peerings is local.
			limits := rootFields(t, rootFields(t, orig)["timeouts"])
			limits["create"] = unknownString
			updateRefusalConfig(t, a.protocolRun, map[string]tftypes.Value{"timeouts": tftypes.NewValue(a.obj.AttributeTypes["timeouts"], limits)})
		} else {
			updateRefusalConfig(t, a.protocolRun, map[string]tftypes.Value{attr: tftypes.NewValue(a.obj.AttributeTypes[attr], tftypes.UnknownValue)})
		}
		early := a.plan(s.state, s.private)
		a.config = orig
		final := a.change(s)
		conforms(t, early.state, final.state)
		if w, _ := a.observe(); w != 0 {
			t.Errorf("plan made %d writes", w)
		}
	})
}

func TestRootValidate(t *testing.T) {
	eachManaged(t, checkRootValidation)
}

func checkRootValidation(t *testing.T, a *rootCase) {
	t.Helper()
	validate := func() []string {
		resp, err := a.ps.ValidateResourceConfig(t.Context(), &tfprotov6.ValidateResourceConfigRequest{
			TypeName: a.typeName, Config: a.dynamic(a.config),
			ClientCapabilities: &tfprotov6.ValidateResourceConfigClientCapabilities{WriteOnlyAttributesAllowed: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		return diagnosticErrors(resp.Diagnostics)
	}
	if diags := validate(); len(diags) > 0 {
		t.Fatal(diags)
	}
	key := "id"
	if a.suffix == webhookSubscriptionResourceSuffix {
		key = "url"
	}
	if a.suffix == vpcSecurityGroupsResourceSuffix {
		key = "vpc"
	}
	updateRefusalConfig(t, a.protocolRun, map[string]tftypes.Value{key: str("bad/path")})
	if len(validate()) == 0 {
		_, errs := a.tryPlan(tftypes.NewValue(a.obj, nil), nil)
		if len(errs) == 0 {
			t.Errorf("plan accepted invalid %s", key)
		}
	}
	if w, _ := a.observe(); w != 0 {
		t.Errorf("planning sent %d writes", w)
	}
}

// A completed synchronous edit must not wait for somebody else's new job.
// For asynchronous writes, let the provider see its own success first.
func TestRootWait(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		p := a.change(s)
		started := time.Now().UTC().Format(time.RFC3339Nano)
		settled := false
		foreign := 0
		var receipt func(map[string]any)
		switch a.suffix {
		case clusterResourceSuffix, instanceGroupResourceSuffix, networkResourceSuffix, fileStoreResourceSuffix:
			receipt = func(row map[string]any) {
				settled = row["state"] == "active" && row["reconciling"] != true && row["displayName"] == "changed"
				if !settled {
					t.Errorf("expected a settled rename, got state %v, reconciling %v and name %v", row["state"], row["reconciling"], row["displayName"])
				}
			}
		}
		a.fault(rootFault{receipt: receipt, alter: func(row map[string]any) {
			if foreign >= 5 {
				return
			}
			switch a.suffix {
			case clusterResourceSuffix, instanceGroupResourceSuffix, networkResourceSuffix:
				foreign++
				row["state"] = "updating"
				if a.suffix == clusterResourceSuffix {
					row["operation"] = map[string]any{"executionId": "outside", "status": "running", "startedAt": started}
				}
			case securityGroupResourceSuffix, vpcSecurityGroupsResourceSuffix:
				if !settled {
					settled = row["state"] == "active"
					return
				}
				foreign++
				row["state"] = "updating"
			case fileStoreResourceSuffix:
				foreign++
				row["reconciling"] = true
				row["operation"] = map[string]any{"executionId": otherDeleteUID, "status": "running", "startedAt": started}
			}
		}, afterWrite: a.updateVerb != "GET"})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		got := a.apply(ctx, s.state, p)
		w, h := a.observe()
		t.Logf("writes %d, observations %d, errors %v", w, h, diagnosticErrors(got.diags))
		if h == 0 {
			t.Fatal("no observations")
		}
		// Release the simulated job after five reads. Even two snapshot
		// reads cannot explain consuming the entire run of busy responses.
		if foreign > 0 && !settled {
			t.Fatal("injected busy responses before the edit settled")
		}
		if foreign == 5 || ctx.Err() != nil {
			t.Errorf("kept polling through %d unrelated busy responses", foreign)
		}
		if foreign == 0 && (h != 1 || len(diagnosticErrors(got.diags)) != 0) {
			t.Error("unexpected wait or refusal in synchronous control")
		}
	})
}

func TestRootGone(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		a.fault(rootFault{status: 404})
		got, _ := a.read(s.state, s.private)
		if !got.IsNull() {
			t.Error("missing object remained in state")
		}
		a.fresh()
		a.fault(rootFault{status: 404})
		result := a.destroy(s.state, s.private)
		if errs := diagnosticErrors(result.diags); len(errs) > 0 || !result.state.IsNull() {
			t.Errorf("destroy of absent object: %v", errs)
		}
		if w, h := a.observe(); w != 0 || h == 0 {
			t.Errorf("destroy of absent object: %d writes, %d refusals", w, h)
		}
	})
}

var adoptUIDLine = regexp.MustCompile(`    adopt_uid = "([^"]+)"`)

// TestRootRecovery replays a create after losing the entire state response.
// The provider may recover the object or refuse creation with takeover
// instructions. It mustn't create a duplicate.
func TestRootRecovery(t *testing.T) {
	eachManaged(t, checkRootRecovery)
}

func checkRootRecovery(t *testing.T, a *rootCase) {
	t.Helper()
	if a.suffix == webhookSubscriptionResourceSuffix {
		checkRootImportRecovery(t, a)
		return
	}
	s := a.seed()
	a.fault(rootFault{})
	null := tftypes.NewValue(a.obj, nil)
	p := a.plan(null, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got := a.apply(ctx, null, p)
	a.mu.Lock()
	accepted := a.accepted
	a.mu.Unlock()

	if accepted > 1 || accepted > 0 && a.suffix != vpcSecurityGroupsResourceSuffix {
		t.Error("accepted a second write")
	}
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		if !got.state.IsNull() {
			t.Error("refusal bound the existing object")
		}
		line := adoptUIDLine.FindStringSubmatch(strings.Join(errs, "\n"))
		if line == nil {
			t.Fatalf("no recovery route: %v", errs)
		}
		updateRefusalConfig(t, a.protocolRun, map[string]tftypes.Value{adoptUIDAttribute: str(line[1])})
		p = a.plan(null, nil)
		got = a.apply(t.Context(), null, p)
		if errs := diagnosticErrors(got.diags); len(errs) > 0 {
			t.Fatalf("the line from the refusal didn't take the object over: %v", errs)
		}
	}
	if a.importID(got) != a.importID(s) {
		t.Fatal("created a second object")
	}
	conforms(t, p.state, got.state)
}

func checkRootImportRecovery(t *testing.T, a *rootCase) {
	t.Helper()
	s := a.seed()
	a.fault(rootFault{})
	null := tftypes.NewValue(a.obj, nil)
	p, errs := a.tryPlan(null, nil)
	if len(errs) > 0 {
		if !strings.Contains(strings.ToLower(strings.Join(errs, " ")), "import") {
			t.Errorf("no recovery route: %v", errs)
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got := a.apply(ctx, null, p)
	a.mu.Lock()
	accepted := a.accepted
	a.mu.Unlock()

	if accepted > 1 || accepted > 0 && a.suffix != vpcSecurityGroupsResourceSuffix {
		t.Error("accepted a second write")
	}
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		if !strings.Contains(strings.ToLower(strings.Join(errs, " ")), "import") {
			t.Errorf("no recovery route: %v", errs)
		}
		if !got.state.IsNull() {
			t.Error("refusal bound the existing object")
		}
	} else {
		if a.importID(got) != a.importID(s) {
			t.Fatal("created a second object")
		}
		conforms(t, p.state, got.state)
	}
}

// An identity change may be refused, or planned as a replacement.
// Resources that hold tenant data also require explicit consent.
func TestRootReplacement(t *testing.T) {
	eachManaged(t, func(t *testing.T, a *rootCase) {
		s := a.seed()
		key, next := "id", "replacement"
		switch a.suffix {
		case vpcSecurityGroupsResourceSuffix:
			key = "vpc"
		case webhookSubscriptionResourceSuffix:
			key, next = "url", "https://other.example.test/"
		}
		change := map[string]tftypes.Value{key: str(next)}
		_, guarded := a.obj.AttributeTypes["allow_replace"]
		if guarded {
			change["allow_replace"] = tftypes.NewValue(tftypes.Bool, false)
		}
		updateRefusalConfig(t, a.protocolRun, change)
		p, errs := a.tryPlan(s.state, s.private)
		if guarded {
			if !strings.Contains(strings.Join(errs, " "), "allow_replace") {
				t.Errorf("missing replacement refusal: %v", errs)
			}
			change["allow_replace"] = tftypes.NewValue(tftypes.Bool, true)
			updateRefusalConfig(t, a.protocolRun, change)
			p, errs = a.tryPlan(s.state, s.private)
		}
		if len(errs) > 0 || len(p.replace) == 0 {
			t.Errorf("no replacement for %s: %v", key, errs)
		}
		if w, _ := a.observe(); w != 0 {
			t.Errorf("plan sent %d writes", w)
		}
	})
}

func TestRootRejectedEdit(t *testing.T) {
	eachManaged(t, checkRootRejectedEdit)
}

func checkRootRejectedEdit(t *testing.T, a *rootCase) {
	t.Helper()
	s := a.seed()
	p := a.change(s)
	a.fault(rootFault{status: 422, verb: a.updateVerb})
	got := a.apply(t.Context(), s.state, p)
	if _, h := a.observe(); h != 1 {
		t.Errorf("expected one refusal, got %d", h)
	}
	if len(diagnosticErrors(got.diags)) == 0 || got.state.IsNull() {
		t.Fatal("refusal lost the error or prior object")
	}
	prior, current := rootFields(t, s.state), rootFields(t, got.state)
	keys := a.update
	if keys == nil {
		keys = map[string]tftypes.Value{"timeouts": {}}
	}
	for key := range keys {
		if !current[key].Equal(prior[key]) {
			t.Errorf("saved refused %s", key)
		}
	}
	a.fresh()
	a.fault(rootFault{})
	read, _ := a.read(got.state, got.private)
	if read.IsNull() {
		t.Fatal("lost original object")
	}
	checkRootDestroyOfUnreadableObject(t, a, s, prior)
}

func checkRootDestroyOfUnreadableObject(t *testing.T, a *rootCase, s applied, prior map[string]tftypes.Value) {
	t.Helper()
	a.fresh()
	a.fault(rootFault{status: 403})
	// Terraform can send null identity on the destroy half of a replacement.
	typ := identityType(t, a.ps, a.typeName)
	empty, err := tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, nil))
	if err != nil {
		t.Fatal(err)
	}
	null := a.dynamic(tftypes.NewValue(a.obj, nil))
	deleted, err := a.ps.ApplyResourceChange(t.Context(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: a.typeName, PriorState: a.dynamic(s.state), Config: null, PlannedState: null,
		PlannedPrivate: s.private, PlannedIdentity: &tfprotov6.ResourceIdentityData{IdentityData: &empty},
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := map[string]string{}
	obj, ok := typ.(tftypes.Object)
	if !ok {
		t.Fatalf("identity has type %T, want object", typ)
	}
	for k := range obj.AttributeTypes {
		var v string
		if err := prior[k].As(&v); err != nil {
			t.Fatal(err)
		}
		identity[k] = v
	}
	if w, h := a.observe(); h == 0 || w > 0 {
		t.Errorf("unreadable object: %d writes and %d refusals", w, h)
	}
	if !s.state.Equal(a.value(deleted.NewState)) {
		t.Error("destroy refusal changed state")
	}
	checkFailedDeleteIdentity(t, deleted, typ, identity)
}
