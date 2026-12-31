package realapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

type walkthroughNodes struct {
	dir         string
	runner      *tfRun
	pick        walkthrough.Picks
	seen        map[string]string // Node UID to name
	observation string
	worker      string // one observed worker's name
	updated     bool   // a previously seen worker now has both updated pool sets
	fake        bool   // the Nodes are the fake's, which changes nothing by itself
}

type walkthroughNode struct {
	Metadata struct {
		Name   string            `json:"name"`
		UID    string            `json:"uid"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Taints []walkthroughTaint `json:"taints"`
	} `json:"spec"`
	Status struct {
		Conditions []struct{ Type, Status string } `json:"conditions"`
	} `json:"status"`
}

const (
	nodesPath     = "/api/v1/nodes"
	nodeConfigAge = 5 * time.Minute
	// A new cluster can refuse its own credentials until its roles are there.
	nodeAccessWait = 5 * time.Minute
	nodeLocalStep  = fullEverything + "-pool-node-local"
)

var (
	nodeLocalTaint  = walkthroughTaint{Key: "walkthrough.example.com/external", Value: "node-only", Effect: "PreferNoSchedule"}
	errNodeConflict = errors.New("conflict: the Node changed before the taint could be written. Check for controllers updating the Node and rerun the check")
)

func walkthroughClient(environment []string) (*k0rdent.ClientWithResponses, error) {
	vars := make(map[string]string)
	for _, line := range environment {
		k, v, _ := strings.Cut(line, "=")
		vars[k] = v
	}
	cred := k0rdent.NewServiceAccountCredential(vars[envVar("CLIENT_ID")], vars[envVar("CLIENT_SECRET")], nil)
	return client(vars[envVar("ENDPOINT")], cred)
}

func (n *walkthroughNodes) kubeconfig(ctx context.Context, id string) (string, error) {
	api, err := walkthroughClient(n.runner.env)
	if err != nil {
		return "", err
	}
	body, err := workloadKubeconfig(ctx, api, n.pick.Region, n.pick.Project, id)
	if err != nil {
		return "", err
	}
	return n.saveKubeconfig(body)
}

func workloadKubeconfig(ctx context.Context, api *k0rdent.ClientWithResponses, region, project, id string) ([]byte, error) {
	deadline, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		body, err := get(deadline, func(ctx context.Context) (*http.Response, error) {
			return api.GetClusterKubeconfig(ctx, region, project, id)
		})
		if err == nil {
			return body, nil
		}
		if !temporaryConfigRead(err) || sleep(deadline, 2*time.Second) != nil {
			return nil, kubeconfigError(id, err)
		}
	}
}

func (n *walkthroughNodes) saveKubeconfig(body []byte) (string, error) {
	body, err := staticWorkloadConfig(body)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(n.dir, "workload-kubeconfig-")
	if err != nil {
		return "", err
	}
	_, err = f.Write(body)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(f.Name()))
	}
	return f.Name(), nil
}

// staticWorkloadConfig checks every entry because kubectl selects the context.
func staticWorkloadConfig(body []byte) ([]byte, error) {
	var config any
	if err := yaml.Unmarshal(body, &config); err != nil {
		return nil, fail("the workload kubeconfig could not be read as YAML")
	}
	fields, ok := config.(map[string]any)
	if !ok {
		switch config.(type) {
		case nil, string:
			// Kubectl rejects a document without kubeconfig fields.
			return body, nil
		default:
			return nil, fail("the workload kubeconfig does not contain kubeconfig fields")
		}
	}
	for key, value := range fields {
		switch strings.ToLower(key) {
		case "users":
			if externalKubeconfigFields(value, "user", "exec", "auth-provider", "tokenfile", "client-certificate", "client-key") {
				return nil, fail("the workload kubeconfig refers to a credential helper or local file. Use the platform's kubeconfig with embedded credentials")
			}
		case "clusters":
			if externalKubeconfigFields(value, "cluster", "certificate-authority") {
				return nil, fail("the workload kubeconfig refers to a local certificate file. Use the platform's kubeconfig with embedded certificates")
			}
		}
	}
	// Pass JSON so kubectl sees the same keys, even with YAML aliases or merges.
	return json.Marshal(fields)
}

func externalKubeconfigFields(value any, section string, forbidden ...string) bool {
	entries, ok := value.([]any)
	if !ok {
		return false
	}
	for _, entry := range entries {
		fields, ok := entry.(map[string]any)
		if ok && externalKubeconfigEntry(fields, section, forbidden) {
			return true
		}
	}
	return false
}

func externalKubeconfigEntry(fields map[string]any, section string, forbidden []string) bool {
	for key, field := range fields {
		if !strings.EqualFold(key, section) {
			continue
		}
		properties, ok := field.(map[string]any)
		if !ok {
			continue
		}
		for name := range properties {
			if slices.Contains(forbidden, strings.ToLower(name)) {
				return true
			}
		}
	}
	return false
}

func workloadKubectl(ctx context.Context, config, verb, path string, input []byte) ([]byte, error) {
	return workloadKubectlWithErrors(ctx, config, verb, path, input, func(stderr []byte) error {
		return workloadCommandError(verb, stderr)
	})
}

func workloadKubectlWithErrors(ctx context.Context, config, verb, path string, input []byte, explain func([]byte) error) ([]byte, error) {
	args := []string{"--kubeconfig=" + config, "--request-timeout=20s", verb, "--raw=" + path}
	if input != nil {
		args = append(args, "-f", "-")
	}
	// #nosec G204 -- Pin checks the kubectl path. Callers use fixed verbs and API paths, with Node names escaped as a single path segment.
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, explain(exit.Stderr)
		}
		return nil, fmt.Errorf("kubectl %s: %w. Check that kubectl is installed and the workload API is reachable", verb, err)
	}
	return out, nil
}

func kubeconfigError(id string, err error) error {
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		return fail("download workload kubeconfig for %s: HTTP %d. Verify the cluster is active and the service account can read its kubeconfig", id, apiErr.StatusCode)
	}
	return fail("download workload kubeconfig for %s failed. Check gateway reachability and service account credentials", id)
}

type nodeAccessDenied string

func (err nodeAccessDenied) Error() string { return string(err) }

func workloadCommandError(verb string, stderr []byte) error {
	// Only report recognized causes. Credential plugins and servers may put
	// arbitrary text, including bearer tokens, on stderr.
	message := strings.ToLower(string(stderr))
	switch {
	case strings.Contains(message, "error from server (conflict)"):
		return errNodeConflict
	case strings.Contains(message, "unauthorized"), strings.Contains(message, "provide credentials"):
		return nodeAccessDenied(fmt.Sprintf("kubectl %s: Unauthorized. Check that the workload kubeconfig token is valid", verb))
	case strings.Contains(message, "forbidden"):
		return nodeAccessDenied(fmt.Sprintf("kubectl %s: Forbidden. Check the service account's workload Node RBAC", verb))
	case strings.Contains(message, "notfound"):
		return fail("kubectl %s: NotFound. Check whether the target Node was replaced", verb)
	case strings.Contains(message, "x509"):
		return fail("kubectl %s: x509 certificate error. Check the workload kubeconfig's CA and API address", verb)
	case strings.Contains(message, "connection refused"), strings.Contains(message, "unable to connect"),
		strings.Contains(message, "i/o timeout"), strings.Contains(message, "no such host"), strings.Contains(message, "deadline exceeded"):
		return fail("kubectl %s: unable to connect. Check routing and DNS from the runner to the workload API", verb)
	default:
		return fail("kubectl %s failed. Check the workload API and kubeconfig credential helper", verb)
	}
}

func (n *walkthroughNodes) withConfig(ctx context.Context, id string, use func(string) error) error {
	config, err := n.kubeconfig(ctx, id)
	if err != nil {
		return err
	}
	defer os.Remove(config)
	return use(config)
}

func nodeWait() (time.Duration, error) {
	if os.Getenv("REAL_API_NODE_WAIT") != "" {
		return seconds("REAL_API_NODE_WAIT", 0)
	}
	return settleTime()
}

func (n *walkthroughNodes) check(ctx context.Context, id, phase string, pools map[string]*walkthroughPool) (err error) {
	wait, err := nodeWait()
	if err != nil {
		return err
	}
	download, err := n.nodeConfigDownload()
	if err != nil {
		return err
	}
	read, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	config := nodeConfig{}
	defer func() { err = errors.Join(err, config.clear()) }()
	start := time.Now()
	last := "no Nodes observed"
	for read.Err() == nil {
		sample, seen, done, err := n.pollNodes(read, download, id, phase, pools, &config)
		seen, err = config.retryAccess(seen, err, start, wait)
		if err != nil && read.Err() == nil {
			return err
		}
		if done && read.Err() == nil {
			*n = sample
			return nil
		}
		if seen != "" && read.Err() == nil {
			last = seen
		}
		if sleep(read, config.pause(time.Since(start))) != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return errStopped
	}
	return fail("Nodes did not settle after %s: %s", took(wait), last)
}

type nodeConfig struct {
	path   string
	opened time.Time
}

func (c *nodeConfig) retryAccess(seen string, err error, start time.Time, wait time.Duration) (string, error) {
	var denied nodeAccessDenied
	if errors.As(err, &denied) && time.Since(start) < min(wait, nodeAccessWait) {
		return err.Error(), c.clear()
	}
	return seen, err
}

func (c nodeConfig) pause(elapsed time.Duration) time.Duration {
	interval := 15 * time.Second
	if elapsed < time.Minute {
		interval = 2 * time.Second
	}
	if c.path != "" {
		interval = min(interval, time.Until(c.opened.Add(nodeConfigAge)))
	}
	return max(0, interval)
}

func (c *nodeConfig) clear() error {
	if c.path == "" {
		return nil
	}
	if err := os.Remove(c.path); err != nil {
		return err
	}
	c.path = ""
	return nil
}

func (n *walkthroughNodes) pollNodes(ctx context.Context, download nodeConfigDownload, id, phase string, pools map[string]*walkthroughPool, config *nodeConfig) (walkthroughNodes, string, bool, error) {
	sample := *n
	nodes, seen, err := n.readWorkloadNodes(ctx, download, id, config)
	if err != nil || seen != "" {
		return sample, seen, false, err
	}
	observationErr := sample.observeNodes(phase, nodes, pools)
	switch {
	case observationErr != nil:
		seen = observationErr.Error()
	case phase == "update" && !sample.updated:
		seen = poolUpdateUnobserved + ". " + sample.observation
	default:
		return sample, sample.observation, true, nil
	}
	return sample, seen, false, nil
}

func (n *walkthroughNodes) readWorkloadNodes(ctx context.Context, download nodeConfigDownload, id string, config *nodeConfig) ([]walkthroughNode, string, error) {
	fresh := config.path == "" || time.Since(config.opened) >= nodeConfigAge
	if fresh {
		retry, err := n.refreshNodeConfig(ctx, download, id, config)
		if err != nil {
			if retry {
				return nil, err.Error(), nil
			}
			return nil, "", err
		}
	}
	read, cancel := context.WithDeadline(ctx, config.opened.Add(nodeConfigAge))
	defer cancel()
	nodes, err := workloadNodeList(read, config.path)
	if err != nil {
		var denied nodeAccessDenied
		if accessDenied := errors.As(err, &denied); fresh && accessDenied {
			return nil, "", err
		}
		return nil, err.Error(), config.clear()
	}
	return nodes, "", nil
}

func (n *walkthroughNodes) refreshNodeConfig(ctx context.Context, download nodeConfigDownload, id string, config *nodeConfig) (bool, error) {
	if err := config.clear(); err != nil {
		return false, err
	}
	opened := time.Now()
	body, err := download(ctx, id)
	if err != nil {
		return temporaryConfigRead(err), kubeconfigError(id, err)
	}
	config.path, err = n.saveKubeconfig(body)
	config.opened = opened
	return false, err
}

type nodeConfigDownload func(context.Context, string) ([]byte, error)

func (n *walkthroughNodes) nodeConfigDownload() (nodeConfigDownload, error) {
	api, err := walkthroughClient(n.runner.env)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, id string) ([]byte, error) {
		return get(ctx, func(ctx context.Context) (*http.Response, error) {
			return api.GetClusterKubeconfig(ctx, n.pick.Region, n.pick.Project, id)
		})
	}, nil
}

func temporaryConfigRead(err error) bool {
	if apiErr, ok := errors.AsType[*k0rdent.APIError](err); ok {
		return apiErr.StatusCode == http.StatusNotFound || passingStatus(apiErr.StatusCode)
	}
	var broken *url.Error
	return errors.As(err, &broken) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func workloadNodeList(ctx context.Context, config string) ([]walkthroughNode, error) {
	raw, err := workloadKubectl(ctx, config, "get", nodesPath, nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []walkthroughNode `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func nodePoolCounts(pools map[string]*walkthroughPool) map[string]int {
	want := map[string]int{}
	for _, pool := range pools {
		if pool.Count > 0 {
			want[pool.Value] = pool.Count
		}
	}
	return want
}

func (n *walkthroughNodes) observeNodes(phase string, items []walkthroughNode, pools map[string]*walkthroughPool) error {
	want := nodePoolCounts(pools)
	counts, seen := map[string]int{}, map[string]string{}
	var worker string
	var unchanged, oldMetadata int
	var updated bool
	for _, node := range items {
		value := node.Metadata.Labels[walkthroughPoolKey]
		if value == "" {
			continue
		}
		uid := node.Metadata.UID
		previouslySeen := n.seen[uid] != ""
		if previouslySeen {
			unchanged++
		}
		role, err := checkNodePool(node, value, want, previouslySeen)
		if err != nil {
			return err
		}
		if role == updatedWorkerPool && value == "worker" {
			oldMetadata++
		}
		if previouslySeen && value == updatedWorkerPool && hasWalkthroughTaint(node, walkthroughPoolTaint(value)) {
			updated = true
		}
		if role != "system" {
			worker = node.Metadata.Name
		}
		counts[role]++
		seen[uid] = node.Metadata.Name
	}
	if !maps.Equal(counts, want) {
		return fail("Node counts by pool label %v, want %v", counts, want)
	}
	n.observation = fmt.Sprintf("%s: %d of %d observed Nodes retained their UID, %d still register the prior worker label", phase, unchanged, len(seen), oldMetadata)
	n.seen, n.worker, n.updated = seen, worker, updated
	return nil
}

func checkNodePool(node walkthroughNode, value string, want map[string]int, previouslySeen bool) (string, error) {
	role := value
	if value == "worker" && want[updatedWorkerPool] > 0 && previouslySeen {
		// An existing Node may keep its original registration metadata.
		role = updatedWorkerPool
	}
	if want[role] == 0 {
		return "", fail("Node %s: unexpected pool label %q", node.Metadata.Name, value)
	}
	wantTaint := walkthroughPoolTaint(value)
	if previouslySeen && role == updatedWorkerPool {
		if hasWalkthroughTaint(node, walkthroughPoolTaint(updatedWorkerPool)) || hasWalkthroughTaint(node, walkthroughPoolTaint("worker")) {
			return role, nil
		}
	} else if hasWalkthroughTaint(node, wantTaint) {
		return role, nil
	}
	return "", fail("Node %s: pool taints %v, want %v", node.Metadata.Name, node.Spec.Taints, wantTaint)
}

func hasWalkthroughTaint(node walkthroughNode, want walkthroughTaint) bool {
	return slices.Contains(node.Spec.Taints, want) && !slices.ContainsFunc(node.Spec.Taints, func(t walkthroughTaint) bool {
		return t.Key == walkthroughPoolKey && t.Effect == want.Effect && t != want
	})
}

func (n *walkthroughNodes) summary() string {
	return fmt.Sprintf("verified labels and taints on Kubernetes Nodes %v (%s)", slices.Sorted(maps.Values(n.seen)), n.observation)
}

func (w walkthroughRun) checkNodeLocalTaint(ctx context.Context, dir, worker string, pool *walkthroughPool, n *walkthroughNodes) error {
	r := w.runner
	cluster, err := readWalkthroughCluster(r, dir, "")
	const plan = "node-local.tfplan"
	defer os.Remove(filepath.Join(dir, plan))
	if err == nil {
		err = n.withNodeLocalTaint(ctx, cluster.ID, func() error {
			if w.hardware() {
				return w.cleanPlan(ctx, nodeLocalStep+"-replan", dir, plan)
			}
			return r.step(ctx, nodeLocalStep+"-replan", dir, tfAction{operation: tfPlan, detailed: true, file: plan})
		})
	}
	if err == nil {
		cluster, err = readWalkthroughCluster(r, dir, plan)
	}
	if err == nil && !sameTaints(cluster.Pools[worker].Taints, pool.taints()) {
		err = fail("pool %s: effective_taints changed after a Node-local taint: %v", worker, cluster.Pools[worker].Taints)
	}
	if err != nil {
		r.failStep(nodeLocalStep, err)
		return err
	}
	r.passPoolStep(nodeLocalStep, "the Node kept its out-of-band taint and effective_taints kept the platform pool set")
	return nil
}

func (n *walkthroughNodes) withNodeLocalTaint(ctx context.Context, id string, replan func() error) (err error) {
	path := nodesPath + "/" + url.PathEscape(n.worker)
	if editErr := n.editNodeTaint(ctx, id, path, nodeLocalTaint, true); editErr != nil {
		return editErr
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		err = errors.Join(err, n.editNodeTaint(cleanup, id, path, nodeLocalTaint, false))
	}()
	if planErr := replan(); planErr != nil {
		return planErr
	}
	return n.withConfig(ctx, id, func(config string) error {
		return n.readNodeLocalTaint(ctx, config, path)
	})
}

func (n *walkthroughNodes) readNodeLocalTaint(ctx context.Context, config, path string) error {
	raw, err := workloadKubectl(ctx, config, "get", path, nil)
	if err != nil {
		return err
	}
	var after walkthroughNode
	if err := json.Unmarshal(raw, &after); err != nil {
		return err
	}
	if n.seen[after.Metadata.UID] != n.worker || !slices.Contains(after.Spec.Taints, nodeLocalTaint) {
		return fail("Node %s did not keep the out-of-band taint through the empty plan", n.worker)
	}
	return nil
}

func (n *walkthroughNodes) editNodeTaint(ctx context.Context, id, path string, taint walkthroughTaint, add bool) error {
	return n.withConfig(ctx, id, func(config string) error {
		var err error
		for range 3 {
			err = replaceNodeTaint(ctx, config, path, taint, add)
			if !errors.Is(err, errNodeConflict) {
				return err
			}
		}
		return err
	})
}

func replaceNodeTaint(ctx context.Context, config, path string, taint walkthroughTaint, add bool) error {
	raw, err := workloadKubectl(ctx, config, "get", path, nil)
	if err != nil {
		return err
	}
	// Keep the Node's resourceVersion and all fields from its GET.
	var node map[string]json.RawMessage
	if err = json.Unmarshal(raw, &node); err != nil {
		return err
	}
	var spec map[string]json.RawMessage
	if err = json.Unmarshal(node["spec"], &spec); err != nil {
		return err
	}
	var taints []json.RawMessage
	if raw := spec["taints"]; raw != nil {
		if err = json.Unmarshal(raw, &taints); err != nil {
			return err
		}
	}
	edited, err := json.Marshal(taint)
	if err != nil {
		return err
	}
	taints = slices.DeleteFunc(taints, func(raw json.RawMessage) bool {
		var t walkthroughTaint
		return json.Unmarshal(raw, &t) == nil && t == taint
	})
	if add {
		taints = append(taints, edited)
	}
	spec["taints"], err = json.Marshal(taints)
	if err != nil {
		return err
	}
	node["spec"], err = json.Marshal(spec)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(node)
	if err != nil {
		return err
	}
	_, err = workloadKubectl(ctx, config, "replace", path, payload)
	return err
}
