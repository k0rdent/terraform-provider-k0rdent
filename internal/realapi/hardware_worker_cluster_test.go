//go:build unix

package realapi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// workloadStandIn sits in front of the fake. It adds what the fake's clusters
// lack, volume claims and their pods, and counts the servers in use after
// every request. The fake serves Nodes and the peering probe.
type workloadStandIn struct {
	t             *testing.T
	upstream      *url.URL
	workload      *httptest.Server
	mu            sync.Mutex
	clusterCA     *x509.CertPool
	clusterAPI    string
	claims, pods  map[string]map[string]any
	peak, held    int64
	lag           int
	refuse        func(*http.Request) bool
	peaks         []string
	refuseClaims  bool
	unboundVolume bool
	probeTarget   string // when set, the connectivity check reaches for this address
	probePull     *standInProbePull
	storage       standInStorage
}

var (
	workloadServer = regexp.MustCompile(`(?m)^(\s+server: )(https://[^/\s]+)`)
	workloadCA     = regexp.MustCompile(`(?m)^(\s+certificate-authority-data: )(.*)$`)
	podSleep       = regexp.MustCompile(`exec sleep (\d+)`)
	workloadObject = regexp.MustCompile(`^/clusters/[^/]+/api/v1/namespaces/default/(persistentvolumeclaims|pods)(?:/([^/]+))?$`)
)

// runWorkerCluster runs hardware mode with the storage claim, against a
// landscape with the pool sizes and the quota of the real run: 3 servers.
func runWorkerCluster(t *testing.T, sc *scenario, plant func(*workloadStandIn)) *workloadStandIn {
	t.Helper()
	w := newWorkloadStandIn(t, sc, plant)
	sc.extra = map[string]string{StorageClaimVariable: "1", "REAL_API_NODE_WAIT": "20", "REAL_API_LEFTOVER_WAIT": "20", "REAL_API_CAPACITY_WAIT": "60",
		// The run pins these two, so neither may reach the platform.
		"TF_VAR_worker_counts": `{"workers":1}`, "REAL_API_NODE_BUDGET": "12",
		// The kubernetes provider would use these if they reached it.
		"KUBE_HOST": "https://127.0.0.1:1", "KUBE_TOKEN": "dummy-not-a-secret"}
	sc.run(t)
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, step := range strings.Fields(readText(filepath.Join(sc.runDir(), "real", "steps"))) {
			if log := sc.read("real", step+".log"); strings.Contains(log, "Terraform will perform") || strings.Contains(log, "Error:") {
				t.Logf("%s:\n%s", step, log)
			}
		}
	})
	return w
}

func newWorkloadStandIn(t *testing.T, sc *scenario, plant func(*workloadStandIn)) *workloadStandIn {
	t.Helper()
	sc.prepare(t)
	sc.clusterType = "walkthrough-storage-claim"
	seedHardwareClusterType(t, sc, 0)
	upstream, err := url.Parse(sc.landURL)
	if err != nil {
		t.Fatal(err)
	}
	w := &workloadStandIn{t: t, upstream: upstream, claims: map[string]map[string]any{}, pods: map[string]map[string]any{}}
	plant(w)
	w.workload = httptest.NewTLSServer(http.HandlerFunc(w.serveWorkload))
	t.Cleanup(w.workload.Close)
	land := httptest.NewServer(http.HandlerFunc(w.servePlatform))
	t.Cleanup(land.Close)
	sc.landURL, sc.host = land.URL, strings.TrimPrefix(land.URL, "http://")
	return w
}

func (w *workloadStandIn) servePlatform(rw http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/projects/demo/quota") {
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(rw, w.quota())
		return
	}
	if w.refuse != nil && w.refuse(r) {
		writeObject(rw, http.StatusForbidden, map[string]any{"error": map[string]any{"code": http.StatusForbidden, "message": "refused by the stand-in"}})
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compute/clusters") {
		w.mu.Lock()
		if w.peak == 3 && w.lag > 0 {
			w.t.Error("the second cluster was created while the quota still charged the first one's servers")
		}
		w.mu.Unlock()
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(w.upstream) }}
	if strings.HasSuffix(r.URL.Path, "/kubeconfig") {
		proxy.ModifyResponse = w.pointAtWorkload
	}
	proxy.ServeHTTP(rw, r)
	if strings.Contains(r.URL.Path, "/projects/demo/compute/") {
		w.count(r)
	}
}

func (w *workloadStandIn) pointAtWorkload(resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if m := workloadServer.FindSubmatch(body); m != nil {
		authority, err := base64.StdEncoding.DecodeString(string(workloadCA.FindSubmatch(body)[2]))
		if err != nil {
			return err
		}
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(authority)
		w.mu.Lock()
		w.clusterAPI, w.clusterCA = string(m[2]), pool
		w.mu.Unlock()
		ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: w.workload.Certificate().Raw}))
		body = workloadServer.ReplaceAll(body, []byte("${1}"+w.workload.URL))
		body = workloadCA.ReplaceAll(body, []byte("${1}"+ca))
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", fmt.Sprint(len(body)))
	return nil
}

// quota limits the project to 3 servers. For a few reads after the first
// cluster disappears from the list, its servers still count against quota.
func (w *workloadStandIn) quota() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	used := w.held
	if w.held == 0 && w.peak == 3 && w.lag > 0 {
		w.lag--
		used = 3
	}
	headroom := max(3-used, 0)
	return fmt.Sprintf(`{"dimensions":[{"dimension":"node_count","unit":"count","enforced":true,"overLimit":false,"limit":3,"used":%[1]d,"headroom":%[2]d,"bindingScope":"tenant","scopes":[{"scope":"tenant","targetId":"org-demo","limit":3,"used":%[1]d,"headroom":%[2]d,"overLimit":false}]}]}`, used, headroom)
}

// count adds up the servers of every cluster and host group the platform still
// lists. A scale shows up some reads after its write, so every request counts.
func (w *workloadStandIn) count(r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var total int64
	for _, list := range [][3]string{{"clusters", "clusters", "nodeCount"}, {"instance-groups", "instanceGroups", "desiredCount"}} {
		status, body, err := call(token, http.MethodGet, w.upstream.String()+"/v1/regions/us-texas-1/projects/demo/compute/"+list[0]+"?limit=100", nil)
		if err != nil || status != http.StatusOK {
			w.t.Errorf("count servers in %s: HTTP %d, %v", list[0], status, err)
			return
		}
		found, err := rows(body, list[1])
		if err != nil {
			w.t.Errorf("count servers in %s: %v", list[0], err)
			return
		}
		for _, object := range found {
			pools, ok := object["nodePools"].([]any)
			if !ok {
				w.t.Errorf("%s has no nodePools: %v", list[0], object)
				return
			}
			for _, pool := range pools {
				fields, isObject := pool.(map[string]any)
				size, ok := fields[list[2]].(float64)
				if !isObject || !ok {
					w.t.Errorf("%s pool has no %s: %v", list[0], list[2], pool)
				}
				total += int64(size)
			}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.peak = max(w.peak, total)
	if len(w.peaks) == 0 || total != w.held {
		w.peaks = append(w.peaks, fmt.Sprintf("%d after %s %s", total, r.Method, filepath.Base(r.URL.Path)))
	}
	w.held = total
	if strings.HasSuffix(r.URL.Path, "/scale") {
		// If adding a server takes about three hours, a pod with a shorter sleep will
		// exit before the operation finishes.
		for _, pod := range w.pods {
			raw, err := json.Marshal(pod)
			if m := podSleep.FindSubmatch(raw); err != nil || m == nil || len(m[1]) < 5 {
				pod["status"] = map[string]any{"phase": "Succeeded"}
			}
		}
	}
}

func (w *workloadStandIn) serveWorkload(rw http.ResponseWriter, r *http.Request) {
	if w.serveStorage(rw, r) {
		return
	}
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, reclaimVolumePath) {
		w.getWorkloadVolume(rw, filepath.Base(r.URL.Path))
		return
	}
	m := workloadObject.FindStringSubmatch(r.URL.Path)
	if m != nil && m[2] == peeringProbeName && w.probePull != nil {
		w.probePull.serve(rw, r)
		return
	}
	if m == nil || m[1] == "pods" && m[2] == peeringProbeName {
		w.forwardWorkload(rw, r)
		return
	}
	var body attrs
	if r.Method == http.MethodPost {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		if err = json.Unmarshal(raw, &body); err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		if m[1] == "pods" && text(object(body["metadata"])["name"]) == peeringProbeName {
			if w.probePull != nil {
				w.probePull.create(rw, body)
				return
			}
			if w.probeTarget != "" {
				raw, err = probeWithTarget(body, w.probeTarget)
				if err != nil {
					http.Error(rw, err.Error(), http.StatusBadRequest)
					return
				}
				r.ContentLength = int64(len(raw))
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			w.forwardWorkload(rw, r)
			return
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	store := w.pods
	if m[1] == "persistentvolumeclaims" {
		store = w.claims
	}
	switch r.Method {
	case http.MethodPost:
		w.createObject(rw, m[1], store, body)
	case http.MethodDelete:
		if object := store[m[2]]; object != nil {
			w.deleteObject(m[1], m[2])
			writeObject(rw, http.StatusOK, object)
			return
		}
		notFound(rw, m[2])
	default:
		object := store[m[2]]
		if object == nil {
			notFound(rw, m[2])
			return
		}
		writeObject(rw, http.StatusOK, object)
	}
}

func (w *workloadStandIn) getWorkloadVolume(rw http.ResponseWriter, name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	claim, named := strings.CutPrefix(name, "pv-")
	if !named || w.claims[claim] == nil {
		writeObject(rw, http.StatusNotFound, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure",
			"reason": "NotFound", "code": http.StatusNotFound, "message": fmt.Sprintf("persistentvolumes %q not found", name)})
		return
	}
	writeObject(rw, http.StatusOK, map[string]any{
		"kind":     "PersistentVolume",
		"metadata": map[string]any{"name": name, "uid": "uid-" + name},
		"spec": map[string]any{"persistentVolumeReclaimPolicy": "Delete",
			"csi":      map[string]any{"volumeHandle": "disk-" + claim},
			"claimRef": map[string]any{"namespace": "default", "name": claim}},
	})
}

func probeWithTarget(body attrs, target string) ([]byte, error) {
	containers := array(object(body["spec"])["containers"])
	if len(containers) != 1 {
		return nil, fmt.Errorf("expected one peering probe container")
	}
	command := array(object(containers[0])["command"])
	if len(command) != 5 || command[3] != "ssh-probe" {
		return nil, fmt.Errorf("expected a peering probe command with a target address")
	}
	command[4] = target
	return json.Marshal(body)
}

func (w *workloadStandIn) forwardWorkload(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	upstream, err := url.Parse(w.clusterAPI)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: w.clusterCA, MinVersion: tls.VersionTLS12}}
	w.mu.Unlock()
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadGateway)
		return
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(upstream) }, Transport: transport}
	defer transport.CloseIdleConnections()
	proxy.ServeHTTP(rw, r)
}

func (w *workloadStandIn) createObject(rw http.ResponseWriter, kind string, store map[string]map[string]any, object attrs) {
	if w.refuseClaims {
		writeObject(rw, http.StatusForbidden, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure",
			"reason": "Forbidden", "code": http.StatusForbidden, "message": "claims and pods are refused here"})
		return
	}
	meta, hasMeta := object["metadata"].(map[string]any)
	spec, hasSpec := object["spec"].(map[string]any)
	name, named := meta["name"].(string)
	if !hasMeta || !hasSpec || !named {
		http.Error(rw, "the object has no name or no spec", http.StatusBadRequest)
		return
	}
	meta["uid"], meta["namespace"], meta["resourceVersion"] = "uid-"+name, "default", "1"
	object["status"] = map[string]any{"phase": "Pending"}
	w.storage.workloadCreates++
	if kind == "pods" {
		if w.storage.noDefault && !w.storage.ready {
			writeObject(rw, http.StatusUnprocessableEntity, attrs{"apiVersion": "v1", "kind": "Status", "status": "Failure",
				"reason": "Invalid", "code": http.StatusUnprocessableEntity, "message": "the pod has no available provisioner"})
			return
		}
		spec["dnsPolicy"], spec["schedulerName"], spec["terminationGracePeriodSeconds"] = "ClusterFirst", "default-scheduler", 30
	} else if !w.storage.admitClaim(rw, spec) {
		return
	}
	store[name] = object
	w.settle()
	writeObject(rw, http.StatusCreated, object)
}

// settle binds a claim once a pod uses it, as a WaitForFirstConsumer class
// does, and runs a pod whose claim exists.
func (w *workloadStandIn) settle() {
	for name, pod := range w.pods {
		claim := w.claims[name]
		if claim == nil {
			continue
		}
		claim["status"] = map[string]any{"phase": "Bound"}
		if spec, ok := claim["spec"].(map[string]any); ok && !w.unboundVolume {
			spec["volumeName"] = "pv-" + name
		}
		pod["status"] = map[string]any{"phase": "Running"}
	}
}

func (w *workloadStandIn) deleteObject(kind, name string) {
	if kind == "pods" {
		delete(w.pods, name)
		if claim := w.claims[name]; claim != nil && claim["deleting"] == true {
			delete(w.claims, name)
		}
		return
	}
	if w.pods[name] != nil {
		w.claims[name]["deleting"] = true // a claim in use stays until its pod is gone
		return
	}
	delete(w.claims, name)
}

func writeObject(rw http.ResponseWriter, code int, object map[string]any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	if err := json.NewEncoder(rw).Encode(object); err != nil {
		log.Printf("workload stand-in: %v", err)
	}
}

func notFound(rw http.ResponseWriter, name string) {
	writeObject(rw, http.StatusNotFound, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"reason": "NotFound", "code": http.StatusNotFound, "message": name + " not found"})
}

func (w *workloadStandIn) serversStayedWithin(t *testing.T, limit int64) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	t.Logf("servers held: %s", strings.Join(w.peaks, ", "))
	if w.peak != limit {
		t.Errorf("the run held %d servers at its peak, want %d: %v", w.peak, limit, w.peaks)
	}
	if len(w.claims)+len(w.pods) != 0 {
		t.Errorf("the workload still has claims %v and pods %v", w.claims, w.pods)
	}
}

func checkWorkerClusterRun(t *testing.T, sc *scenario) {
	t.Helper()
	w := runWorkerCluster(t, sc, func(w *workloadStandIn) { w.lag = 3 })
	if code := sc.wait(); code != 0 {
		t.Fatalf("the run with the storage claim exited %d:\n%s", code, sc.output())
	}
	sc.passed(WorkerClusterChecks()...)
	sc.passed("fake/"+HardwarePeeringProof, "real/"+HardwarePeeringProof)
	sc.passed("preflight", "fake drift", "record", "fake/pool-metadata-destroy", "fake/full-everything-pool-node-local")
	sc.leftNothing()
	sc.unlocked()
	w.serversStayedWithin(t, 3)
	for line := range strings.SplitSeq(readText(filepath.Join(sc.runDir(), "results.txt")), "\n") {
		if strings.HasPrefix(line, "PASS") {
			t.Log(line)
		}
	}
}

func checkFailedPeeringProbe(t *testing.T, sc *scenario) {
	t.Helper()
	newWorkloadStandIn(t, sc, func(w *workloadStandIn) { w.probeTarget = "192.168.255.254" })
	sc.run(t)
	if code := sc.wait(); code == 0 {
		t.Fatal("a run whose probe could not reach the host passed")
	}
	sc.passed("fake/"+HardwarePeeringProof, "real/"+HardwareCatalogProof, "real/full-everything-replan", "real/full-everything-destroy")
	sc.has(filepath.Join(sc.runDir(), "results.txt"), `FAIL +real/`+HardwarePeeringProof+` +peering connectivity not proven\. The probe pod failed before it read an SSH banner`)
	if _, err := os.Stat(sc.record); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected no hardware record after the probe failed, stat returned %v", err)
	}
	sc.leftNothing()
	sc.unlocked()
}

// checkRefusedClaimKeepsPoolChecks verifies that a refused claim fails the
// create apply and every claim check. The cluster remains available, so the
// label, growth, and Node checks still run and pass.
func checkRefusedClaimKeepsPoolChecks(t *testing.T, sc *scenario) {
	t.Helper()
	w := runWorkerCluster(t, sc, func(w *workloadStandIn) { w.refuseClaims = true })
	if code := sc.wait(); code == 0 {
		t.Fatal("a run whose claim was refused passed")
	}
	checkOnlyFailed(t, sc, workerApply, workerReplan, claimMade, claimBound, claimChecks, claimReplan, claimRunning, claimDestroyed)
	sc.says("no record written: a step failed")
	sc.leftNothing()
	w.serversStayedWithin(t, 3)
}

// The first destroy and the label update are each refused once. The cleanup
// frees the first cluster's servers, and the update is sent again before the
// growth, so every check that doesn't need those two still passes.
func checkRefusalsKeepLaterChecks(t *testing.T, sc *scenario) {
	t.Helper()
	var destroy, update sync.Once
	w := runWorkerCluster(t, sc, func(w *workloadStandIn) {
		w.refuse = func(r *http.Request) (refused bool) {
			cluster := strings.Contains(r.URL.Path, "/compute/clusters/")
			switch {
			case cluster && r.Method == http.MethodDelete:
				destroy.Do(func() { refused = true })
			case cluster && r.Method == http.MethodPatch:
				update.Do(func() { refused = true })
			}
			return refused
		}
	})
	if code := sc.wait(); code == 0 {
		t.Fatal("a run with a refused destroy and a refused update passed")
	}
	checkOnlyFailed(t, sc, fullEverything+"-destroy", poolStep+"update-apply", poolStep+"update-replan", poolStep+"update-state", poolStep+"update-nodes")
	sc.passed("cleanup real/full-everything", "real/"+updateRetry)
	sc.leftNothing()
	w.serversStayedWithin(t, 3)
}

func checkOnlyFailed(t *testing.T, sc *scenario, failed ...string) {
	t.Helper()
	results := filepath.Join(sc.runDir(), "results.txt")
	for _, name := range WorkerClusterChecks() {
		if slices.Contains(failed, strings.TrimPrefix(name, "real/")) {
			sc.has(results, `FAIL +`+regexp.QuoteMeta(name)+` `)
		} else {
			sc.passed(name)
		}
	}
}

const standInProbeImage = "registry.example.com/test/probe:1.36.1"

type standInProbePull struct {
	t       *testing.T
	exists  atomic.Bool
	deleted atomic.Bool
}

func (p *standInProbePull) create(w http.ResponseWriter, body attrs) {
	spec := object(body["spec"])
	if spec["activeDeadlineSeconds"] != float64(600) || peeringProbeWait != 11*time.Minute {
		p.t.Errorf("peering pod deadline = %v, polling limit = %s, want 600s and 11m", spec["activeDeadlineSeconds"], peeringProbeWait)
	}
	containers := array(spec["containers"])
	if len(containers) != 1 || object(containers[0])["image"] != standInProbeImage {
		p.t.Errorf("peering containers = %v, want image %s", containers, standInProbeImage)
	}
	p.exists.Store(true)
	writeObject(w, http.StatusCreated, body)
}

func (p *standInProbePull) serve(w http.ResponseWriter, r *http.Request) {
	if !p.exists.Load() {
		notFound(w, peeringProbeName)
		return
	}
	if r.Method == http.MethodDelete {
		p.exists.Store(false)
		p.deleted.Store(true)
	}
	writeObject(w, http.StatusOK, attrs{"apiVersion": "v1", "kind": "Pod", "status": attrs{
		"phase": "Failed", "reason": "DeadlineExceeded", "containerStatuses": []attrs{{
			"name": "probe", "state": attrs{"waiting": attrs{"reason": "ImagePullBackOff"}},
		}},
	}})
}

func checkPeeringPullFailure(t *testing.T, sc *scenario) {
	t.Helper()
	pull := &standInProbePull{t: t}
	newWorkloadStandIn(t, sc, func(w *workloadStandIn) { w.probePull = pull })
	sc.extra = map[string]string{probeImageVariable: standInProbeImage}
	sc.run(t)
	if sc.wait() == 0 {
		t.Fatal("a run whose probe could not pull its image passed")
	}
	sc.passed("fake/"+HardwarePeeringProof, "real/"+HardwareCatalogProof, "real/full-everything-destroy")
	sc.has(filepath.Join(sc.runDir(), "results.txt"), `FAIL +real/`+HardwarePeeringProof+` +peering connectivity not proven\. The probe pod could not pull its image \(ImagePullBackOff\)`)
	if pull.exists.Load() || !pull.deleted.Load() {
		t.Error("the failing peering pod was not deleted")
	}
	if _, err := os.Stat(sc.record); !os.IsNotExist(err) {
		t.Errorf("expected no hardware record after the image pull failed, stat returned %v", err)
	}
	sc.leftNothing()
	sc.unlocked()
}
