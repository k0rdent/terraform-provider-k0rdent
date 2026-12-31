package acceptance

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const (
	startupTaintName  = "example.com/startup"
	startupTaintHCL   = `{ key = "example.com/startup", value = "pending", effect = "NoSchedule" }`
	dedicatedTaintHCL = `{ key = "dedicated", value = "cpu", effect = "NoSchedule" }`
)

// workloadNode is a cluster's Node, with every other field kept for the write.
type workloadNode struct {
	name   string
	taints []string // keys
	object map[string]any
}

// workloadClient reaches a cluster's own Kubernetes API, as a controller
// running in the cluster would.
type workloadClient struct {
	t             *testing.T
	server, token string
	http          *http.Client
}

func newWorkloadClient(t *testing.T, api acceptanceAPI, cluster string) workloadClient {
	t.Helper()
	var config string
	// The fake issues it a few reads after the cluster is active.
	if !testwait.Within(t.Context(), 30*time.Second, 100*time.Millisecond, func(ctx context.Context) bool {
		status, body, err := api.readContext(ctx, clusterAPIPath(cluster)+"/kubeconfig")
		config = string(body)
		return err == nil && status == http.StatusOK
	}) {
		t.Fatalf("the fake issued no kubeconfig for %s", cluster)
	}
	field := func(name string) string {
		m := regexp.MustCompile(`(?m)^\s+` + name + `: (\S+)$`).FindStringSubmatch(config)
		if m == nil {
			t.Fatalf("the kubeconfig has no %s", name)
		}
		return m[1]
	}
	ca, err := base64.StdEncoding.DecodeString(field("certificate-authority-data"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("the kubeconfig's CA is no certificate")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	return workloadClient{t: t, server: field("server"), token: field("token"),
		http: &http.Client{Transport: transport, Timeout: 10 * time.Second}}
}

func (w workloadClient) call(method, path string, in, out any) {
	w.t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		w.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(w.t.Context(), method, w.server+path, bytes.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+w.token)
	resp, err := w.http.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		w.t.Fatalf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		w.t.Fatal(err)
	}
}

// nodes is the pool's Nodes, in name order.
func (w workloadClient) nodes(pool string) []workloadNode {
	w.t.Helper()
	var list struct{ Items []map[string]any }
	w.call(http.MethodGet, "/api/v1/nodes", nil, &list)
	var out []workloadNode
	for _, object := range list.Items {
		raw, err := json.Marshal(object)
		if err != nil {
			w.t.Fatal(err)
		}
		var node struct {
			Metadata struct{ Name string }
			Spec     struct{ Taints []struct{ Key string } }
		}
		if err := json.Unmarshal(raw, &node); err != nil {
			w.t.Fatal(err)
		}
		if !strings.Contains(node.Metadata.Name, "-"+pool+"-") {
			continue
		}
		n := workloadNode{name: node.Metadata.Name, object: object}
		for _, taint := range node.Spec.Taints {
			n.taints = append(n.taints, taint.Key)
		}
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b workloadNode) int { return strings.Compare(a.name, b.name) })
	return out
}

// clear removes one taint from a Node.
func (w workloadClient) clear(node workloadNode, key string) {
	w.t.Helper()
	spec, hasSpec := node.object["spec"].(map[string]any)
	taints, hasTaints := spec["taints"].([]any)
	if !hasSpec || !hasTaints {
		w.t.Fatalf("Node %s has no taints", node.name)
	}
	spec["taints"] = slices.DeleteFunc(taints, func(taint any) bool {
		fields, ok := taint.(map[string]any)
		return ok && fields["key"] == key
	})
	w.call(http.MethodPut, "/api/v1/nodes/"+node.name, node.object, &map[string]any{})
}

// A controller clears a startup taint from a Node. The provider resends the
// pool's taints only when the configured set changes. Plans, refreshes, renames,
// scaling, and label changes leave the taint off the Node. The provider sends
// no taint update for a second cluster configured with the same taints.
func TestAccCluster_TaintClearedFromANodeIsNotSentAgain(t *testing.T) {
	t.Parallel()
	const name, other, pool = "acc-cleared-taint", "acc-untouched-taint", "cpu-workers"
	const taints = "taints = [" + startupTaintHCL + ", " + dedicatedTaintHCL + "]"
	c, api, _, _ := newOwnFakeRun(t, func(o *fakeserver.Options) { o.WorkloadNodes = true })
	s := &taintsScenario{t: t, tr: newLifecycleTraceOf(t, name, c, api.endpoint), name: name, pool: pool,
		ref: mixedVersionRef, display: "acceptance", count: 1}
	s.extra = strings.Replace(poolMetadataConfig(other, "untouched", map[string]string{pool: "node_count = 1, " + taints}),
		`"test"`, `"other"`, 1)

	s.write(taints)
	c.destroyOnCleanup()
	if _, writes := s.command("apply", "-auto-approve"); len(writes) != 2 {
		t.Fatalf("the create sent %d writes, want one for each cluster:\n%s", len(writes), strings.Join(writes, "\n"))
	}
	workload := newWorkloadClient(t, api, name)
	nodes := workload.nodes(pool)
	if len(nodes) != 1 || !slices.Contains(nodes[0].taints, startupTaintName) {
		t.Fatalf("the pool's Nodes are %+v, want one with the startup taint", nodes)
	}
	workload.clear(nodes[0], startupTaintName)
	// The cleared Node stays clear. One that joins later has the whole set.
	expectNodes := func(when string, want int) {
		t.Helper()
		now := workload.nodes(pool)
		if len(now) != want {
			t.Errorf("%s: the pool has %d Nodes, want %d", when, len(now), want)
		}
		for _, node := range now {
			if tainted := node.name != nodes[0].name; slices.Contains(node.taints, startupTaintName) != tainted {
				t.Errorf("%s: Node %s has taints %v, want the startup taint: %t", when, node.name, node.taints, tainted)
			}
		}
	}
	expectNodes("cleared", 1)

	send := func(when string, want []string, args ...string) {
		t.Helper()
		code, writes := s.command(args...)
		if code != 0 {
			t.Errorf("%s: terraform %v exited %d, want no change", when, args, code)
		}
		if len(writes) != len(want) {
			t.Errorf("%s: sent %d writes, want %d:\n%s", when, len(writes), len(want), strings.Join(writes, "\n"))
			return
		}
		for i, pattern := range want {
			if !regexp.MustCompile(pattern).MatchString(writes[i]) {
				t.Errorf("%s: write %d is\n%s\nwant one matching\n%s", when, i, writes[i], pattern)
			}
		}
	}
	send("plan", nil, "plan", "-detailed-exitcode")
	send("refresh-only plan", nil, "plan", "-refresh-only", "-detailed-exitcode")
	send("refresh", nil, "apply", "-refresh-only", "-auto-approve")
	send("apply without a change", nil, "apply", "-auto-approve")

	change := func(when, fields string, want string) {
		t.Helper()
		s.write(fields)
		send(when, []string{want}, "apply", "-auto-approve")
		send("plan after the "+when, nil, "plan", "-detailed-exitcode")
	}
	s.display = "renamed"
	change("rename", taints, patchBody(name, "200", `{"displayName":"renamed"}`))
	expectNodes("rename", 1)

	s.count = 2
	change("scale", taints, `^POST \S+/clusters/`+name+`/scale -> 20\d `+
		regexp.QuoteMeta(`{"nodePools":[{"id":"`+pool+`","nodeCount":2}]}`)+`$`)
	expectNodes("scale", 2)

	const labels = `labels = { role = "cpu" }, `
	change("label change", labels+taints, patchBody(name, "202", `{"nodePools":[{"id":"`+pool+`","labels":{"role":"cpu"}}]}`))
	expectNodes("label change", 2)

	// Changing the configured taints sends the full set, including the startup taint.
	change("taint change", labels+"taints = ["+startupTaintHCL+"]",
		taintsPatch(name, pool, fmt.Sprintf(`[{"effect":"NoSchedule","key":%q,"value":"pending"}]`, startupTaintName)))
}
