package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccCluster_RealPoolMetadataProof(t *testing.T) {
	t.Parallel()
	c := newCLIRun(t)
	if !realAPI {
		c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	}
	name := "acc-pool-proof-" + strings.ToLower(rand.Text())
	path := clusterAPIPath(name)
	ref, ids, counts := realProofPools(t)
	start, target := counts[accWorkerPool], counts[accWorkerPool]+1
	if status, _, err := currentAcceptanceAPI().read(path); err != nil || status != http.StatusNotFound {
		t.Fatalf("expected unused cluster ID %s: HTTP %d, %v", name, status, err)
	}
	writes := recordRealPoolWrites(t, c, path)
	var uid string
	defer func() {
		s := poolProofStep{t: t, name: "destroy"}
		defer s.report()
		api := currentAcceptanceAPI()
		owned := s.ownedObjects(api, path, uid)
		out, code := c.runUnthrottled(func() {}, "destroy", "-auto-approve")
		s.checkCommand("destroy", out, code)
		deleted := false
		for _, w := range writes() {
			w.log(t)
			if w.method == http.MethodDelete && w.path == path {
				s.compare("DELETE HTTP", fmt.Sprint(w.status), "204")
				deleted = true
			}
		}
		if uid != "" && !deleted {
			s.fail("destroy sent no cluster DELETE")
		}
		if status, _, err := api.read(path); err != nil || status != http.StatusNotFound {
			s.fail("cluster GET after destroy: HTTP %d, fake 404 (%v)", status, err)
			cancelAndRemoveClusterFromFakeWith(t, api, path, uid)
		}
		if status, _, err := api.read(path); err != nil || status != http.StatusNotFound {
			s.fail("cluster still resolves after cleanup: HTTP %d (%v)", status, err)
		}
		for _, list := range owned {
			if rows := s.ownedRows(api, list); len(rows) != 0 {
				s.fail("cleanup left %s matching %s", list.field, list.path)
			}
		}
		s.checkEmptyState(c)
		s.success = "cluster absent and Terraform state empty"
		if uid != "" {
			s.success += "; owned VPC, network and instance lookups empty"
		}
	}()

	var previous map[string]poolProofPool
	for _, stage := range []poolProofStage{
		{name: "create", method: http.MethodPost, path: strings.TrimSuffix(path, "/"+name), status: http.StatusCreated, state: "creating", count: start},
		{name: "update", method: http.MethodPatch, path: path, status: http.StatusAccepted, state: "updating", count: start},
		{name: "omit-taints", method: http.MethodPatch, path: path, status: http.StatusAccepted, state: "updating", count: start},
		{name: "scale", method: http.MethodPost, path: path + "/scale", status: http.StatusOK, state: "updating", count: target},
	} {
		s := poolProofStep{t: t, name: stage.name}
		pools := stage.pools(ids)
		c.write(stage.config(name, ref, counts, pools))
		out, code := c.runUnthrottled(func() {}, "apply", "-auto-approve")
		got := writes()
		for _, w := range got {
			w.log(t)
		}
		if len(got) != 1 || got[0].method != stage.method || got[0].path != stage.path {
			s.fail("saw %d writes, expected one %s %s", len(got), stage.method, stage.path)
		} else {
			stage.checkWrite(&s, got[0], ids, counts, previous, pools)
		}
		applied := s.checkCommand("apply", out, code)
		readUID := stage.checkRead(&s, path, ids, counts, pools)
		if uid == "" {
			uid = readUID
		}
		if applied {
			if readUID == "" || readUID != uid {
				s.fail("cluster UID %q, expected the original UID %q", readUID, uid)
			}
			if stage.name == "omit-taints" {
				s.checkEffectiveTaints(c, ids)
			}
			for _, args := range [][]string{{"plan", "-detailed-exitcode"}, {"plan", "-refresh-only", "-detailed-exitcode"}} {
				out, code := c.runUnthrottled(func() {}, args...)
				s.checkCommand(strings.Join(args, " "), out, code)
				if n := len(writes()); n != 0 {
					s.fail("%v sent %d writes", args, n)
				}
			}
		}
		s.success = fmt.Sprintf("pools=%v HTTP=%d worker-count=%d plan=empty refresh-only=empty", ids, stage.status, stage.count)
		s.report()
		if !applied || readUID == "" || readUID != uid {
			return
		}
		previous = pools
	}
}

// Pick two worker pools when possible. The API forbids metadata on a
// control-plane pool. Starting at the worker minimum exercises zero-to-one
// on the kind type and avoids needing an existing reservation there.
func realProofPools(t *testing.T) (ref string, ids []string, counts map[string]int) {
	t.Helper()
	s := poolProofStep{t: t, name: "pools", success: "cluster type read failed"}
	defer s.report()
	status, raw, err := currentAcceptanceAPI().readContext(t.Context(), clusterTypeRef)
	var ct struct {
		VersionID string `json:"versionId"`
		NodePools []struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Min     int    `json:"nodeCountMin"`
			Default *int   `json:"nodeCountDefault"`
			Max     *int   `json:"nodeCountMax"`
		} `json:"nodePools"`
	}
	if status != http.StatusOK || err != nil || json.Unmarshal(raw, &ct) != nil || ct.VersionID == "" {
		s.abort("reading %s: HTTP %d (%v), expected a cluster type version", clusterTypeRef, status, err)
	}
	var available, companions []string
	worker := false
	counts = make(map[string]int)
	minima := make(map[string]int)
	for _, p := range ct.NodePools {
		available = append(available, p.ID+"("+p.Role+")")
		minima[p.ID] = p.Min
		if p.Default == nil {
			counts[p.ID] = p.Min
			if p.Role == "control-plane" {
				counts[p.ID] = max(1, p.Min)
			}
		}
		if p.Role != "worker" {
			continue
		}
		if p.ID == accWorkerPool {
			worker = true
			if p.Max != nil && *p.Max <= p.Min {
				s.abort("worker %s cannot scale within its bounds %d..%d", p.ID, p.Min, *p.Max)
			}
		} else {
			companions = append(companions, p.ID)
		}
	}
	if !worker {
		s.abort("%s does not name a worker pool in %v", realWorkerPool, available)
	}
	slices.Sort(available)
	slices.Sort(companions)
	ids = append(ids, accWorkerPool)
	if len(companions) != 0 {
		ids = append(ids, companions[0])
	}
	for _, id := range ids {
		counts[id] = minima[id]
	}
	s.success = fmt.Sprintf("type=%s available=%v exercised=%v", accClusterType, available, ids)
	return clusterTypeRef + "/versions/" + ct.VersionID, ids, counts
}

type poolProofStage struct {
	name, method, path, state string
	status, count             int
}

type poolProofTaint struct {
	Key    string `json:"key"`
	Effect string `json:"effect"`
	Value  string `json:"value,omitempty"`
}

type poolProofPool struct {
	Labels map[string]string
	Taints []poolProofTaint
}

func (st poolProofStage) pools(ids []string) map[string]poolProofPool {
	pools := make(map[string]poolProofPool, len(ids))
	for _, id := range ids {
		kept := poolProofTaint{Key: "proof-dedicated", Effect: "NoSchedule", Value: id}
		p := poolProofPool{Labels: map[string]string{"proof-role": id + "-next", "proof-added": "yes"}}
		switch st.name {
		case "create":
			p.Labels = map[string]string{"proof-role": id, "proof-remove": "yes"}
			p.Taints = []poolProofTaint{kept, {Key: "proof-remove", Effect: "NoExecute"}}
		case "update":
			p.Taints = []poolProofTaint{kept}
		}
		pools[id] = p
	}
	return pools
}

func (st poolProofStage) config(name, ref string, counts map[string]int, pools map[string]poolProofPool) string {
	var config strings.Builder
	fmt.Fprintf(&config, "resource %q \"test\" {\n  id = %q\n  cluster_type = %q\n  node_pool = {\n", clusterType, name, ref)
	for _, id := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(&config, "    %q = {\n      node_count = %d\n", id, st.nodes(id, counts))
		if p, ok := pools[id]; ok {
			fmt.Fprintf(&config, "      labels = %s\n", proofJSON(p.Labels))
			if p.Taints != nil {
				fmt.Fprintf(&config, "      taints = %s\n", proofJSON(p.Taints))
			}
		}
		config.WriteString("    }\n")
	}
	config.WriteString("  }\n}\n")
	return formatHCL(config.String())
}

func (st poolProofStage) nodes(id string, counts map[string]int) int {
	if id == accWorkerPool {
		return st.count
	}
	return counts[id]
}

type poolProofWrite struct {
	method, path string
	status       int
	request      []byte
	response     []byte
	bearer       string
}

// The recorder tees the cluster mutations only. Token calls, reads, headers,
// and credentials never enter the transcript.
func recordRealPoolWrites(t *testing.T, c *cliRun, path string) func() []poolProofWrite {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	collection := path[:strings.LastIndexByte(path, '/')]
	var mu sync.Mutex
	var writes []*poolProofWrite
	type writeKey struct{}
	proxy := &httputil.ReverseProxy{
		Transport: provider.NewPlatformTransport(),
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(upstream) },
		ModifyResponse: func(r *http.Response) error {
			w, ok := r.Request.Context().Value(writeKey{}).(*poolProofWrite)
			if !ok {
				return nil
			}
			body, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			mu.Lock()
			w.status, w.response = r.StatusCode, body
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(body))
			return err
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !pipelineRecorderClient(r) {
			http.Error(rw, "proof proxy is local to the CLI", http.StatusForbidden)
			return
		}
		p := r.URL.Path
		if r.Method == http.MethodPost && p == collection ||
			(r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete) &&
				(p == path || strings.HasPrefix(p, path+"/")) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(rw, "could not record request", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			w := &poolProofWrite{method: r.Method, path: p, request: body,
				bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
			mu.Lock()
			writes = append(writes, w)
			mu.Unlock()
			proxy.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), writeKey{}, w)))
			return
		}
		proxy.ServeHTTP(rw, r)
	}))
	t.Cleanup(server.Close)
	c.addEnv(provider.EnvVar("ENDPOINT"), server.URL)
	return func() []poolProofWrite {
		mu.Lock()
		defer mu.Unlock()
		got := make([]poolProofWrite, 0, len(writes))
		for _, w := range writes {
			got = append(got, *w)
		}
		writes = nil
		return got
	}
}

func (w poolProofWrite) log(t *testing.T) {
	t.Helper()
	t.Logf("%s %s request=%q response HTTP %d body=%q", w.method, w.path,
		proofSafe(string(w.request), w.bearer), w.status, proofSafe(string(w.response), w.bearer))
}

func proofSafe(text, bearer string) string {
	if bearer != "" {
		text = strings.ReplaceAll(text, bearer, "[redacted]")
	}
	for _, secret := range secretNeedles() {
		if secret.value != "" {
			text = strings.ReplaceAll(text, secret.value, "[redacted]")
		}
	}
	return text
}

type poolProofStep struct {
	t             *testing.T
	name, success string
	diffs         []string
}

func (s *poolProofStep) report() {
	s.t.Helper()
	if len(s.diffs) > 0 {
		s.t.Logf("PROOF %s diff %s", s.name, strings.Join(s.diffs, "; "))
		return
	}
	s.t.Logf("PROOF %s ok %s", s.name, s.success)
}

func (s *poolProofStep) fail(format string, args ...any) {
	s.t.Helper()
	detail := proofSafe(fmt.Sprintf(format, args...), "")
	s.t.Error(detail)
	s.diffs = append(s.diffs, strings.Join(strings.Fields(detail), " "))
}

func (s *poolProofStep) abort(format string, args ...any) {
	s.t.Helper()
	s.fail(format, args...)
	s.t.FailNow()
}

func (s *poolProofStep) compare(field, got, fake string) {
	if got != fake {
		s.diffs = append(s.diffs, proofSafe(fmt.Sprintf("%s real=%q fake=%q", field, got, fake), ""))
	}
}

func (s *poolProofStep) checkCommand(command, output string, code int) bool {
	s.t.Helper()
	if code != 0 {
		s.t.Logf("Terraform %s output:\n%s", command, proofSafe(output, ""))
		s.fail("Terraform %s exited %d, fake exits 0", command, code)
	}
	return code == 0
}

type proofObject = map[string]json.RawMessage

type poolProofCluster struct {
	UID       string        `json:"uid"`
	State     string        `json:"state"`
	NodePools []proofObject `json:"nodePools"`
	Operation struct {
		Status string `json:"status"`
	} `json:"operation"`
}

func proofJSON(v any) string {
	// All callers supply JSON types, including raw values that came from a
	// decoded JSON object. A value that still can't be encoded matches
	// nothing it's compared with, so the check it's part of fails.
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("<unencodable %T: %v>", v, err)
	}
	return string(b)
}

func proofField(raw json.RawMessage) string {
	if raw == nil {
		return "<omitted>"
	}
	return canonicalJSON(raw)
}

func proofPool(rows []proofObject, id string) proofObject {
	for _, row := range rows {
		if string(row["id"]) == proofJSON(id) {
			return row
		}
	}
	return nil
}

func (st poolProofStage) checkWrite(s *poolProofStep, w poolProofWrite, ids []string, counts map[string]int, previous, pools map[string]poolProofPool) {
	s.t.Helper()
	if w.status != st.status {
		s.fail("%s HTTP %d, fake HTTP %d (response logged above)", st.method, w.status, st.status)
	}
	var sent poolProofCluster
	if err := json.Unmarshal(w.request, &sent); err != nil {
		s.fail("decode %s request: %v", st.method, err)
	} else {
		st.checkRequest(s, sent.NodePools, ids, counts, pools)
		if st.name != "create" {
			var fields proofObject
			if err := json.Unmarshal(w.request, &fields); err != nil || len(fields) != 1 || fields["nodePools"] == nil {
				s.fail("%s request must carry nodePools alone", st.name)
			}
		}
	}
	var reply poolProofCluster
	if err := json.Unmarshal(w.response, &reply); err != nil || reply.State == "" {
		s.compare("mutation response", "no cluster body", "cluster body")
		return
	}
	s.compare("mutation state", reply.State, st.state)
	s.compare("mutation operation status", reply.Operation.Status, "running")
	for _, id := range ids {
		row := proofPool(reply.NodePools, id)
		current := previous[id]
		if st.name == "create" {
			current = pools[id]
		}
		want := pools[id]
		pendingLabels, pendingTaints, pendingCount := "<omitted>", "<omitted>", "<omitted>"
		switch st.name {
		case "update":
			pendingLabels, pendingTaints = proofJSON(want.Labels), fakeProofTaints(want.Taints)
		case "omit-taints":
			pendingTaints = "[]"
		case "scale":
			if id == accWorkerPool {
				pendingCount = fmt.Sprint(st.count)
			}
		}
		s.compare(id+" mutation pool presence", fmt.Sprint(row != nil), "true")
		s.compare(id+" mutation labels", proofField(row["labels"]), proofJSON(current.Labels))
		s.compare(id+" mutation taints", proofField(row["taints"]), fakeProofTaints(current.Taints))
		s.compare(id+" targetLabels", proofField(row["targetLabels"]), pendingLabels)
		s.compare(id+" targetTaints", proofField(row["targetTaints"]), pendingTaints)
		s.compare(id+" targetNodeCount", proofField(row["targetNodeCount"]), pendingCount)
	}
}

func (st poolProofStage) checkRequest(s *poolProofStep, sent []proofObject, ids []string, counts map[string]int, pools map[string]poolProofPool) {
	s.t.Helper()
	want := make(map[string]map[string]any)
	switch st.name {
	case "create":
		for id := range counts {
			want[id] = map[string]any{"id": id, "nodeCount": st.nodes(id, counts)}
			if p, ok := pools[id]; ok {
				want[id]["labels"], want[id]["taints"] = p.Labels, p.Taints
			}
		}
	case "update", "omit-taints":
		for _, id := range ids {
			p := pools[id]
			want[id] = map[string]any{"id": id, "taints": []poolProofTaint{}}
			if st.name == "update" {
				want[id]["labels"], want[id]["taints"] = p.Labels, p.Taints
			}
		}
	case "scale":
		want[accWorkerPool] = map[string]any{"id": accWorkerPool, "nodeCount": st.count}
	}
	if len(sent) != len(want) {
		s.fail("request has %d nodePools entries, expected %d", len(sent), len(want))
	}
	for _, id := range slices.Sorted(maps.Keys(want)) {
		// Compare parsed objects so JSON key ordering cannot mask a difference.
		row := proofPool(sent, id)
		if got, expected := canonicalJSON([]byte(proofJSON(row))), canonicalJSON([]byte(proofJSON(want[id]))); got != expected {
			s.fail("request pool %s = %s, expected %s", id, got, expected)
		}
	}
}

func fakeProofTaints(taints []poolProofTaint) string {
	if len(taints) == 0 {
		return "<omitted>"
	}
	return canonicalJSON([]byte(proofJSON(taints)))
}

func (st poolProofStage) checkRead(s *poolProofStep, path string, ids []string, counts map[string]int, pools map[string]poolProofPool) string {
	s.t.Helper()
	status, body, err := currentAcceptanceAPI().read(path)
	var got poolProofCluster
	if status != http.StatusOK || err != nil || json.Unmarshal(body, &got) != nil {
		s.fail("cluster GET HTTP %d (fake 200), expected a cluster body: %v", status, err)
		return ""
	}
	s.compare("settled operation status", got.Operation.Status, "succeeded")
	if got.State != "active" {
		s.fail("settled state %q, fake active", got.State)
	}
	for _, id := range ids {
		row, want := proofPool(got.NodePools, id), pools[id]
		if row == nil {
			s.fail("API GET omitted pool %s", id)
			continue
		}
		if nodes := proofField(row["nodeCount"]); nodes != fmt.Sprint(st.nodes(id, counts)) {
			s.fail("GET pool %s nodeCount=%s, fake %d", id, nodes, st.nodes(id, counts))
		}
		if labels := proofField(row["labels"]); labels != proofJSON(want.Labels) {
			s.fail("GET pool %s labels=%s, fake %s", id, labels, proofJSON(want.Labels))
		}
		s.compare(id+" GET taints wire form", proofField(row["taints"]), fakeProofTaints(want.Taints))
		var stored []poolProofTaint
		if raw := row["taints"]; raw != nil && json.Unmarshal(raw, &stored) != nil {
			s.fail("GET pool %s has invalid taints JSON", id)
		}
		slices.SortFunc(stored, func(a, b poolProofTaint) int { return strings.Compare(a.Key, b.Key) })
		if !slices.Equal(stored, want.Taints) {
			s.fail("GET pool %s taints=%s, fake %s", id, proofJSON(stored), proofJSON(want.Taints))
		}
		for _, field := range []string{"targetLabels", "targetTaints", "targetNodeCount"} {
			s.compare(id+" settled "+field, proofField(row[field]), "<omitted>")
		}
	}
	return got.UID
}

func (s *poolProofStep) checkEffectiveTaints(c *cliRun, ids []string) {
	s.t.Helper()
	out, code := c.runCode("show", "-json")
	var state struct {
		Values struct {
			Root struct {
				Resources []struct {
					Address string
					Values  struct {
						NodePool map[string]proofObject `json:"node_pool"`
					}
				}
			} `json:"root_module"`
		}
	}
	if code != 0 || json.Unmarshal([]byte(out), &state) != nil {
		s.fail("could not read effective_taints from Terraform state (terraform show exit %d)", code)
		return
	}
	for _, row := range state.Values.Root.Resources {
		if row.Address == clusterAddr {
			for _, id := range ids {
				pool := row.Values.NodePool[id]
				value := proofField(pool["effective_taints"])
				if pool == nil || value != "null" && value != "[]" {
					s.fail("state pool %s effective_taints=%s, want an empty set", id, value)
				}
			}
			return
		}
	}
	s.fail("Terraform state has no %s", clusterAddr)
}

type poolProofList struct{ path, field string }

func (s *poolProofStep) ownedObjects(api acceptanceAPI, path, uid string) []poolProofList {
	s.t.Helper()
	if uid == "" {
		return nil
	}
	project, _, _ := strings.Cut(path, "/compute/")
	vpcs := poolProofList{project + "/networking/vpcs?limit=500&ownerKind=cluster&ownerId=" + url.QueryEscape(uid), "vpcs"}
	lists := []poolProofList{vpcs, {project + "/compute/instances?limit=1&clusterUuid=" + url.QueryEscape(uid), "instances"}}
	for _, vpc := range s.ownedRows(api, vpcs) {
		var name string
		if raw := vpc["ufoCrName"]; raw != nil && json.Unmarshal(raw, &name) == nil && name != "" {
			lists = append(lists, poolProofList{project + "/networking/networks?limit=1&vpc=" + url.QueryEscape(name), "networks"})
		}
	}
	return lists
}

func (s *poolProofStep) ownedRows(api acceptanceAPI, list poolProofList) []proofObject {
	s.t.Helper()
	status, body, err := api.read(list.path)
	var fields proofObject
	var rows []proofObject
	if status != http.StatusOK || err != nil || json.Unmarshal(body, &fields) != nil ||
		json.Unmarshal(fields[list.field], &rows) != nil {
		s.fail("lookup %s: HTTP %d, expected a %s array (%v)", list.path, status, list.field, err)
	}
	return rows
}

func (s *poolProofStep) checkEmptyState(c *cliRun) {
	s.t.Helper()
	out, code := c.runCode("state", "pull")
	if code == 0 && strings.TrimSpace(out) == "" || code != 0 && strings.Contains(out, "No state file was found") {
		return
	}
	var state struct {
		Resources []struct{ Mode string }
	}
	if code != 0 || json.Unmarshal([]byte(out), &state) != nil {
		s.fail("could not check Terraform state after destroy (exit %d)", code)
	}
	for _, row := range state.Resources {
		if row.Mode == "managed" {
			s.fail("Terraform still has a managed resource after destroy")
		}
	}
}
