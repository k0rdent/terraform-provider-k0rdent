package realapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindclients"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// TestRealAPIStack is make real-api-stack: it builds the local kind stack make
// real-api-check runs against, from the platform API's source, and writes the
// env file the check sources. It creates the kind cluster, loads the API's
// images, installs the API in mock mode with the in-cluster mock identity
// provider, starts the port-forwards, seeds what the check needs and issues
// its two service accounts. Every step reuses what's already there, so it
// also refreshes a stack after a reboot, which stops the port-forwards. It
// writes the env file on every run, keeping only credentials that still work.
// TESTING.md has the steps around it, and what it reads.
//
// It's here, not in the check, because it signs in as the stack's
// administrator and publishes a catalog through operations no tenant has,
// which the provider's client doesn't hold.
func TestRealAPIStack(t *testing.T) {
	if os.Getenv("REAL_API_STACK") != "1" {
		t.Skip("make real-api-stack sets REAL_API_STACK=1")
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	o := newOutput(os.Stdout, os.Stderr)
	if err := buildStack(context.Background(), o, repo); err != nil {
		t.Fatal(err)
	}
}

// What the API source's kind manifest seeds, and what the stack seeds on top.
// The organization and the administrator are the manifest's; the rest are
// this stack's.
const (
	kindOrg     = "kind"
	kindAdminID = "usr-kind-admin"
	// The ConfigMap that marks a kind cluster as one make real-api-stack made.
	kindMarker      = "real-api-kind-setup"
	kindMachineType = "mt-standard"
	kindPool        = "pool-tenant-v4"
	// make live upgrades across this type's versions, so it gets three.
	kindClusterType = "seed-ct-local"
	kindVersions    = 3
	// A cluster type shaped like the fake's gpu-training: kind-ct-subnets'
	// networks and worker pool, a control-plane pool beside it and three
	// versions, for the tests that name a control-plane pool or a second
	// version. Its id sorts after kind-ct-subnets, so the walkthroughs that
	// take the first type by id still take that one.
	kindTwoPoolType     = "kind-ct-two-pools"
	kindControlPlane    = "control-plane"
	kindTwoPoolVersions = 3
	// A second region with no cluster serving it, as the API source's
	// values-kind-region-lock.yaml adds one, and a project locked to it, for
	// the tests that ask for a project in a region it isn't in. Only with
	// REAL_API_SECOND_REGION=1: look/ reads every region the stack lists, and
	// the gateway answers 404 for one no cluster serves, so the default stack
	// lists only the regions it serves, as a real landscape does.
	kindOtherRegion  = "local-2"
	kindOtherProject = "kind-other"
	kindProjectSA    = "sa-terraform-real-api-project"
	kindOrgSA        = "sa-terraform-real-api-org"
	// What a kind stack can't do that a walkthrough asks for. TESTING.md says why.
	kindGapsNamed = "subnet-cidr no-hosts"
)

// kindStack is one run of make real-api-stack.
type kindStack struct {
	o                                  *output
	repo, src, cluster, ctx, envFile   string
	run, logs, version, manifest       string
	adminEmail, adminKind, chart, vals string
	offset                             int
	reused                             bool
	gw, auth, mock, admin              string
	region, project, twoPoolV2         string
	secondRegion                       bool
}

func buildStack(ctx context.Context, o *output, repo string) error {
	s, err := checkStackInputs(o, repo)
	if err != nil {
		return err
	}
	started := time.Now()
	for _, step := range []func(context.Context) error{s.install, s.forward, s.seed, s.seedStorage, s.credentials} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	o.say("\n%sReady%s in %s. API %s on %s, gateway %s.\n\nRun the check from this repository:\n\n    . %s\n    make real-api-check\n",
		o.green+o.b, o.rset, took(time.Since(started)), s.version, s.ctx, s.gw, s.envFile)
	return nil
}

// checkStackInputs checks the API source is the tagged release
// ci/real-api/api-version names, unchanged, and reads what the stack needs
// from it.
func checkStackInputs(o *output, repo string) (*kindStack, error) {
	s := &kindStack{o: o, repo: repo, src: os.Getenv("REAL_API_SOURCE"), cluster: cmp.Or(os.Getenv("REAL_API_KIND_CLUSTER"), "k0rdent-rc5"),
		envFile: cmp.Or(os.Getenv("REAL_API_ENV_FILE"), filepath.Join(repo, ".live", "real-api-kind.env")), run: filepath.Join(repo, ".live", "real-api-kind")}
	// A ~ that reached here unexpanded, as from `env REAL_API_SOURCE=~/...` in zsh.
	if rest, ok := strings.CutPrefix(s.src, "~"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		s.src = os.Getenv("HOME") + rest
	}
	s.ctx, s.logs = "kind-"+s.cluster, filepath.Join(s.run, "logs")
	s.secondRegion = os.Getenv("REAL_API_SECOND_REGION") == "1"
	if err := need("kind", "kubectl", "helm", "docker", "go", "make", "git"); err != nil {
		return nil, err
	}
	if s.src == "" {
		return nil, errors.New("REAL_API_SOURCE is not set. Check out the platform API's source at the version in ci/real-api/api-version and set REAL_API_SOURCE to it. TESTING.md has the steps")
	}
	if mk, err := os.ReadFile(filepath.Join(s.src, "Makefile")); err != nil || !regexp.MustCompile(`(?m)^kind-install:`).Match(mk) {
		return nil, fail("%s has no kind-install make target. REAL_API_SOURCE must be the platform API's source checkout", s.src)
	}
	offset := cmp.Or(os.Getenv("REAL_API_PORT_OFFSET"), "6000")
	n, err := strconv.Atoi(offset)
	if err != nil || n < 0 || (len(offset) > 1 && offset[0] == '0') || strings.ContainsAny(offset, "+-") {
		return nil, errors.New("REAL_API_PORT_OFFSET must be a whole number, such as 6000")
	}
	s.offset = n
	if s.version, err = WantAPIVersion(repo); err != nil {
		return nil, err
	}
	if err := s.checkSourceTag(); err != nil {
		return nil, err
	}

	if err := s.readSourceManifest(); err != nil {
		return nil, err
	}

	if err := s.makeRunDirectories(); err != nil {
		return nil, err
	}
	s.gw, s.auth, s.mock = s.url(8000), s.url(8083), s.url(8190)
	o.good("API source at %s, cluster %s, gateway on %s", s.version, s.cluster, s.gw)
	return s, nil
}

// manifestField is the administrator's field k in the manifest: the first
// line after its id that sets k.
func manifestField(manifest, k string) string {
	_, after, ok := strings.Cut(manifest, "id: "+kindAdminID+"\n")
	if !ok {
		return ""
	}
	for _, l := range strings.Split(after, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == k+":" {
			return f[1]
		}
	}
	return ""
}

// srcVar is a variable of the API source's Makefile.
func (s *kindStack) srcVar(name string) string {
	cmd := exec.Command("make", "-s", "--no-print-directory", "-C", s.src, "-f", "Makefile", "-f", "-", "real-api-print")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("real-api-print:\n\t@printf \"%%s\\n\" \"$(%s)\"\n", name))
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (s *kindStack) url(port int) string { return "http://localhost:" + strconv.Itoa(port+s.offset) }

// logged runs a step with its output in logs/<name>.log, and on a failure
// shows the log's end and fails with next.
func (s *kindStack) logged(ctx context.Context, name, next string, f func(io.Writer) error) error {
	log := filepath.Join(s.logs, name+".log")
	s.o.note("%s: log in %s", name, strings.TrimPrefix(log, s.repo+"/"))
	w, err := os.Create(log)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	started := time.Now()
	err = f(w)
	if err != nil {
		fmt.Fprintln(w, err)
	}
	if err != nil || ctx.Err() != nil {
		raw := []byte(readText(log))
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		fmt.Fprintln(s.o.err, strings.Join(lines[max(0, len(lines)-20):], "\n"))
		return fail("%s failed. %s", name, next)
	}
	s.o.good("%s, %s", name, took(time.Since(started)))
	return nil
}

// cmd runs name with args, its output to w.
func cmd(w io.Writer, extraEnv []string, name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr, c.Env = w, w, append(os.Environ(), extraEnv...)
	return c.Run()
}

func (s *kindStack) make(w io.Writer, args ...string) error {
	return cmd(w, nil, "make", append([]string{"-C", s.src}, args...)...)
}

func (s *kindStack) kubectl(args ...string) string {
	out, err := exec.Command("kubectl", append([]string{"--context", s.ctx}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// claim refuses a kind cluster of that name the stack setup didn't make and
// that runs no platform API, unless REAL_API_KIND_REUSE=1, so it never
// installs into a cluster that's another tool's. With REAL_API_FRESH=1 it
// deletes the cluster, but only when the marker says the setup made it.
func (s *kindStack) claim(ctx context.Context) error {
	clusters, err := exec.Command("kind", "get", "clusters").Output()
	if err != nil {
		return fail("kind get clusters: %v", err)
	}
	if !slices.Contains(strings.Fields(string(clusters)), s.cluster) {
		return nil
	}
	fresh := os.Getenv("REAL_API_FRESH") == "1"
	out, markerErr := exec.Command("kubectl", "--context", s.ctx, "-n", "default", "get", "configmap", kindMarker, "-o", "json").Output()
	var marker struct {
		Data struct {
			MadeBy string `json:"made-by"`
			Reused string `json:"reused"`
		} `json:"data"`
	}
	validMarker := markerErr == nil && json.Unmarshal(out, &marker) == nil &&
		(marker.Data.Reused == "true" || marker.Data.Reused == "false")
	if !validMarker || marker.Data.MadeBy != "make real-api-stack" {
		s.reused = true
		if fresh {
			return fail("REAL_API_FRESH=1 deletes only a kind cluster make real-api-stack made, and %s has no valid %s ConfigMap in its default namespace. If nothing else needs it: kind delete cluster --name %s, then run this again. Or set REAL_API_KIND_CLUSTER to another name", s.cluster, kindMarker, s.cluster)
		}
		if s.kubectl("get", "deploy", "--all-namespaces", "--field-selector", "metadata.name=compute", "-o", "name") == "" && os.Getenv("REAL_API_KIND_REUSE") != "1" {
			return fail("kind cluster %s is there already, make real-api-stack didn't make it, and it runs no platform API. Set REAL_API_KIND_CLUSTER to another name, or REAL_API_KIND_REUSE=1 to install into it anyway", s.cluster)
		}
		return nil
	}
	s.reused = marker.Data.Reused == "true"
	if !fresh {
		return nil
	}
	if s.reused {
		return fail("REAL_API_FRESH=1 deletes only a kind cluster make real-api-stack made, and %s is one it found and installed into. If nothing else needs it: kind delete cluster --name %s, then run this again", s.cluster, s.cluster)
	}
	s.reused = false
	return s.logged(ctx, "delete-cluster", "Delete it by hand: kind delete cluster --name "+s.cluster, func(w io.Writer) error {
		return cmd(w, nil, "kind", "delete", "cluster", "--name", s.cluster)
	})
}

// install makes or claims the kind cluster and installs the API with the
// values the stack needs on top of the chart's kind values: the API version's
// images, the second region beside the kind values' local when it's asked
// for, and the sign-in callback on this stack's forwarded auth port. Without
// the second region the kind values' own list applies, and the install drops
// a second region an earlier run added.
//
// Multi-region provisioning uses the API checkout's Go version from go.work.
func (s *kindStack) install(ctx context.Context) error {
	s.o.step("The cluster and the API")
	regions := ""
	if s.secondRegion {
		regions = "  regions: global local " + kindOtherRegion + "\n"
	}
	overlay := filepath.Join(s.run, "values.yaml")
	if err := os.WriteFile(overlay, fmt.Appendf(nil, "global:\n  imageTag: %s\n%sauth:\n  env:\n    AUTH_CALLBACK_URL: %s/v1/regions/global/auth/callback\n", s.version, regions, s.auth), 0o600); err != nil {
		return err
	}
	manifest, err := s.stackManifest()
	if err != nil {
		return err
	}
	if err := s.claim(ctx); err != nil {
		return err
	}
	if err := s.dropSecondRegion(ctx); err != nil {
		return err
	}
	name := "KIND_CLUSTER_NAME=" + s.cluster
	for _, st := range []struct {
		name, next string
		f          func(io.Writer) error
	}{
		{"helm-deps", "Check " + s.src + " builds its charts: make -C " + s.src + " helm-dep-build", func(w io.Writer) error { return s.make(w, "helm-dep-build") }},
		{"cluster", "Check docker is running. To start again: REAL_API_FRESH=1 make real-api-stack", func(w io.Writer) error { return s.make(w, "kind-cluster-up", name) }},
		{"mark", "Check kubectl reaches " + s.ctx + ", then run this again.", s.mark},
		{"images", "The images are private: docker login ghcr.io with an account that can read the API's packages, then run this again.", func(w io.Writer) error { return s.loadImages(w, overlay) }},
		{"upstream-images", "Check docker can pull from Docker Hub, then run this again.", func(w io.Writer) error { return s.make(w, "kind-load-upstream", name) }},
		{"install", "Read the log, and kubectl --context " + s.ctx + " get pods -A for a pod that isn't ready.", func(w io.Writer) error {
			return s.make(w, "kind-install", name, "MOCK_MODE=true", "KIND_SECRETS="+overlay)
		}},
		{"identity-provider", "Read the log, then run this again.", func(w io.Writer) error {
			return s.make(w, "kind-multi-install-extras", "KIND_GLOBAL_CLUSTER="+s.cluster)
		}},
		{"provision", "Read the log, then run this again. It's safe to repeat.", func(w io.Writer) error {
			return cmd(w, []string{"MANIFEST=" + manifest, "GOTOOLCHAIN=auto"}, "make", "-C", s.src, "kind-multi-provision-mock", "KIND_GLOBAL_CLUSTER="+s.cluster)
		}},
	} {
		if err := s.logged(ctx, st.name, st.next, st.f); err != nil {
			return err
		}
	}
	return nil
}

// stackManifest writes the kind manifest with more roles for the
// administrator to issue the organization's walkthrough service account and
// publish the region's catalog.
func (s *kindStack) stackManifest() (string, error) {
	raw, err := os.ReadFile(s.manifest)
	if err != nil {
		return "", err
	}
	before, after, ok := strings.Cut(string(raw), "\npolicies:\n")
	if !ok {
		return "", errors.New("the source's kind manifest has no policies block. The stack setup needs updating for the API's version")
	}
	var b strings.Builder
	b.WriteString(before + "\npolicies:\n")
	for _, r := range []string{"compute-admin:org", "cluster-admin:platform", "compute-admin:platform", "infrastructure-admin:platform", "storage-admin:platform"} {
		role, scope, _ := strings.Cut(r, ":")
		fmt.Fprintf(&b, "  - role: %s\n    principal: {type: user, id: %s}\n", role, kindAdminID)
		if scope == "org" {
			fmt.Fprintf(&b, "    scope: {type: org, org: %s}\n", kindOrg)
		} else {
			b.WriteString("    scope: {type: platform}\n")
		}
		fmt.Fprintf(&b, "    displayName: %s on the %s, for the real-API check\n", role, scope)
	}
	b.WriteString(after)
	path := filepath.Join(s.run, "manifest.yaml")
	return path, os.WriteFile(path, []byte(b.String()), 0o600)
}

// mark leaves the ConfigMap claim looks for, saying whether the setup made
// the cluster or installed into one it found.
func (s *kindStack) mark(w io.Writer) error {
	gen := exec.Command("kubectl", "--context", s.ctx, "-n", "default", "create", "configmap", kindMarker,
		"--from-literal=made-by=make real-api-stack", "--from-literal=reused="+strconv.FormatBool(s.reused), "--dry-run=client", "-o", "yaml")
	yaml, err := gen.Output()
	if err != nil {
		return err
	}
	apply := exec.Command("kubectl", "--context", s.ctx, "apply", "-f", "-")
	apply.Stdin, apply.Stdout, apply.Stderr = bytes.NewReader(yaml), w, w
	return apply.Run()
}

// loadImages pulls each of the API's own images the chart deploys at this
// version on the host, where docker is logged in, and loads it into the
// node, which can't pull private images. An image the node already has is
// skipped. The images are rendered from the chart, so a new service needs no
// change here.
func (s *kindStack) loadImages(w io.Writer, overlay string) error {
	arch, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		return err
	}
	rendered, err := exec.Command("helm", "template", "real-api", s.chart, "--set", "global.namespace=real-api", "-f", s.vals, "-f", overlay).Output()
	if err != nil {
		return fail("helm template: %v", err)
	}
	var images []string
	for _, m := range regexp.MustCompile(`(?m)^ *image: *"?([^" \n]*)"?`).FindAllStringSubmatch(string(rendered), -1) {
		if strings.HasPrefix(m[1], "ghcr.io/") && strings.HasSuffix(m[1], ":"+s.version) {
			images = append(images, m[1])
		}
	}
	if images = slices.Compact(slices.Sorted(slices.Values(images))); len(images) == 0 {
		return fail("the chart rendered no image tagged %s", s.version)
	}
	for _, img := range images {
		if exec.Command("docker", "exec", s.cluster+"-control-plane", "crictl", "inspecti", img).Run() == nil {
			fmt.Fprintln(w, "on the node already:", img)
			continue
		}
		if exec.Command("docker", "image", "inspect", img).Run() != nil {
			if err := cmd(w, nil, "docker", "pull", "-q", "--platform", "linux/"+strings.TrimSpace(string(arch)), img); err != nil {
				return fail("could not pull %s", img)
			}
		}
		if err := cmd(w, nil, "kind", "load", "docker-image", img, "--name", s.cluster); err != nil {
			return err
		}
	}
	return nil
}

func status(u string) int {
	c := http.Client{Timeout: 8 * time.Second, Transport: ownPool()}
	resp, err := c.Get(u)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (s *kindStack) forward(ctx context.Context) error {
	s.o.step("Port-forwards")
	if err := s.logged(ctx, "port-forward", "Read the log, then run this again.", func(w io.Writer) error {
		return s.make(w, "kind-port-forward", "KIND_CLUSTER_NAME="+s.cluster, "KIND_PF_PORT_OFFSET="+strconv.Itoa(s.offset))
	}); err != nil {
		return err
	}
	var gw, auth int
	for range 30 {
		if gw, auth = status(s.gw+"/"), status(s.auth+"/healthz"); gw != 0 && gw < 500 && auth == 200 {
			break
		}
		if sleep(ctx, 2*time.Second) != nil {
			return ctx.Err()
		}
	}
	if gw == 0 || gw >= 500 {
		return fail("the gateway at %s answered %d. %s says where each forward logs", s.gw, gw, filepath.Join(s.logs, "port-forward.log"))
	}
	if auth != 200 {
		return fail("auth at %s/healthz answered %d, not 200. %s says where each forward logs", s.auth, auth, filepath.Join(s.logs, "port-forward.log"))
	}
	s.o.good("the gateway answers on %s", s.gw)
	return nil
}

// call sends one request to the stack, as token if it's set, and returns the
// status and body.
func call(token, method, u string, body any) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, r)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c := http.Client{Timeout: 30 * time.Second, Transport: ownPool(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

// publish creates one object as the administrator, and takes one that's
// already there: 200 answers a repeat of the same body, 409 a different one.
func (s *kindStack) publish(what, path string, body any) error {
	_, _, err := s.publishStatus(what, path, body)
	return err
}

func (s *kindStack) publishStatus(what, path string, body any) (int, []byte, error) {
	code, out, err := call(s.admin, http.MethodPost, s.gw+path, body)
	switch {
	case err == nil && code == 201:
		s.o.good("published %s", what)
	case err == nil && (code == 200 || code == 409):
		s.o.good("%s is there already", what)
	default:
		fmt.Fprintln(s.o.err, string(out[:min(len(out), 600)]))
		return code, nil, fail("publishing %s answered %d (%v). Read %s for the administrator's roles, then run this again", what, code, err, filepath.Join(s.logs, "provision.log"))
	}
	return code, out, nil
}

// availableVersions is the id of each of the type's available versions, by
// its version number.
func (s *kindStack) availableVersions(ct string) (map[int]string, error) {
	code, out, err := call(s.admin, http.MethodGet, s.gw+"/v1/regions/"+s.region+"/compute/cluster-types/"+ct+"/versions?status=available", nil)
	if err != nil || code != 200 {
		return nil, fail("could not list the versions of %s (HTTP %d)", ct, code)
	}
	var list struct {
		Versions []struct {
			VersionID, Status string
			Version           int
		}
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}
	ids := map[int]string{}
	for _, v := range list.Versions {
		if v.Status == "available" {
			ids[v.Version] = v.VersionID
		}
	}
	return ids, nil
}

// publishVersions publishes versions of the type until want are available,
// and returns their ids by version number. A new version carries every field
// of the one before, so only the description changes. In mock mode an
// upgrade between them runs the API's whole upgrade path but the build.
func (s *kindStack) publishVersions(ct string, want int) (map[int]string, error) {
	have, err := s.availableVersions(ct)
	for tries := 1; err == nil && len(have) < want; tries++ {
		if tries > want {
			return nil, fail("published versions of %s, but only %d are available", ct, len(have))
		}
		code, _, cerr := call(s.admin, http.MethodPost, s.gw+"/v1/regions/"+s.region+"/compute/cluster-types/"+ct+"/versions",
			map[string]any{"status": "available", "description": fmt.Sprintf("Version %d", len(have)+1)})
		if cerr != nil || (code != 200 && code != 201) {
			return nil, fail("publishing a version of %s answered %d, not 201", ct, code)
		}
		have, err = s.availableVersions(ct)
	}
	if err != nil {
		return nil, err
	}
	s.o.good("%s has %d available versions", ct, len(have))
	return have, nil
}

// twoPoolTypeBody is kind-ct-subnets' body with a standalone control plane
// and the control-plane pool it's built from.
func twoPoolTypeBody(region string) map[string]any {
	b := clusterTypeBody(kindTwoPoolType, region, true)
	b["displayName"] = "Kind cluster type with a control-plane pool"
	b["k8s"] = k8sBody(map[string]any{"type": "standalone", "replicas": 1, "bootstrapConfig": map[string]any{}, "opConfig": map[string]any{}})
	b["nodePools"] = []any{
		map[string]any{"id": kindControlPlane, "role": "control-plane", "machineType": kindMachineType,
			"nodeCountDefault": 1, "networkAttachment": map[string]any{}},
		workerPoolBody(true),
	}
	return b
}

func clusterTypeBody(id, region string, subnets bool) map[string]any {
	net := func(id string) map[string]any {
		return map[string]any{"id": id, "vpc": "fabric", "type": "evpn", "evpn": map[string]any{"type": "l2vpn"}}
	}
	vpcs := []any{map[string]any{"id": "fabric", "backend": "nico"}}
	schema := map[string]any{"vpcs": vpcs, "networks": []any{net("mgmt")}}
	display := "Kind cluster type"
	if subnets {
		display = "Kind cluster type with subnets"
		schema = map[string]any{"vpcs": vpcs, "networks": []any{net("mgmt"), net("data")}, "subnets": []any{
			map[string]any{"id": "mgmt", "network": "mgmt", "cidr": "10.0.200.0/24"},
			map[string]any{"id": "data", "network": "data", "prefixLength": 26, "addressPool": "/v1/regions/" + region + "/networking/address-pools/" + kindPool},
		}}
	}
	return map[string]any{
		"id": id, "displayName": display, "networkSchema": schema,
		"k8s":       k8sBody(map[string]any{"type": "hcp", "replicas": 3, "bootstrapConfig": map[string]any{}, "opConfig": map[string]any{}}),
		"nodePools": []any{workerPoolBody(subnets)},
	}
}

// k8sBody is a kind cluster type's k8s section, with controlPlane.
func k8sBody(controlPlane map[string]any) map[string]any {
	return map[string]any{"k0sNetworkProvider": "calico", "k0sVersion": "v1.36.1+k0s.0",
		"podCidrs": []string{"10.0.0.0/17"}, "serviceCidrs": []string{"10.96.0.0/12"},
		"clusterTemplateName": "tmpl-v1", "clusterTemplateVersion": "v1", "services": []any{},
		"controlPlane": controlPlane,
		"workers":      map[string]any{"defaults": map[string]any{}}}
}

// workerPoolBody is a kind cluster type's worker pool, attached to the mgmt
// network when the type has subnets.
func workerPoolBody(subnets bool) map[string]any {
	attach := map[string]any{}
	if subnets {
		attach = map[string]any{"ethernets": map[string]any{"eth0": map[string]any{"connectToNetwork": map[string]any{"name": "mgmt"}}}}
	}
	return map[string]any{"id": "worker", "role": "worker", "machineType": kindMachineType, "nodeCountDefault": 2, "networkAttachment": attach}
}

func subnetTypeBody(region string) map[string]any {
	body := clusterTypeBody(kindSubnetType, region, true)
	pool := workerPoolBody(true)
	pool["labels"] = map[string]any{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"}
	pool["taints"] = []any{
		map[string]any{"key": "accelerator", "effect": "NoExecute"},
		map[string]any{"key": "gpu", "value": "reserved", "effect": "NoSchedule"},
	}
	body["nodePools"] = []any{pool}
	return body
}

func TestKindPoolMetadata(t *testing.T) {
	pools, ok := subnetTypeBody("r")["nodePools"].([]any)
	if !ok || len(pools) != 1 {
		t.Fatalf("pools = %v, want one", pools)
	}
	pool, ok := pools[0].(map[string]any)
	if !ok {
		t.Fatalf("pool = %v, want an object", pools[0])
	}
	wantLabels := map[string]any{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"}
	wantTaints := []any{
		map[string]any{"key": "accelerator", "effect": "NoExecute"},
		map[string]any{"key": "gpu", "value": "reserved", "effect": "NoSchedule"},
	}
	if !reflect.DeepEqual(pool["labels"], wantLabels) {
		t.Errorf("labels = %v, want %v", pool["labels"], wantLabels)
	}
	if !reflect.DeepEqual(pool["taints"], wantTaints) {
		t.Errorf("taints = %v, want %v", pool["taints"], wantTaints)
	}
}

// seed publishes what the check and the acceptance tests build from: a
// machine type, an address pool, a cluster type with three versions, one
// with subnets, one with subnets and a control-plane pool, and a project in
// the second region.
func (s *kindStack) seed(context.Context) error {
	s.o.step("What the check builds from")
	var err error
	if s.admin, err = s.adminToken(); err != nil {
		return err
	}
	s.o.good("signed in as %s through the mock identity provider", s.adminEmail)
	if err = s.where(); err != nil {
		return err
	}
	s.o.good("region %s, project %s", s.region, s.project)
	base := "/v1/regions/" + s.region
	if err = s.publish("machine type "+kindMachineType, base+"/infrastructure/machine-types", map[string]any{
		"name": kindMachineType, "infrastructureProvider": "nico", "selector": map[string]any{},
		"config": map[string]any{"image": map[string]any{"infrastructureProvider": "nico", "url": "https://example.invalid/image.qcow2",
			"checksum": strings.Repeat("0", 64)}}}); err != nil {
		return err
	}
	if err = s.publish("address pool "+kindPool, base+"/networking/address-pools", map[string]any{
		"id": kindPool, "displayName": "Tenant subnets (kind)", "routable": false, "ipVersion": "IPV4",
		"prefixes": []string{"10.0.128.0/18"}, "minPrefixLength": 20, "maxPrefixLength": 30}); err != nil {
		return err
	}
	if err = s.publish("cluster type "+kindClusterType, base+"/compute/cluster-types", clusterTypeBody(kindClusterType, s.region, false)); err != nil {
		return err
	}
	if _, err = s.publishVersions(kindClusterType, kindVersions); err != nil {
		return err
	}
	if err = s.publish("cluster type "+kindSubnetType, base+"/compute/cluster-types", subnetTypeBody(s.region)); err != nil {
		return err
	}
	if err = s.publish("cluster type "+kindTwoPoolType, base+"/compute/cluster-types", twoPoolTypeBody(s.region)); err != nil {
		return err
	}
	versions, err := s.publishVersions(kindTwoPoolType, kindTwoPoolVersions)
	if err != nil {
		return err
	}
	if s.twoPoolV2 = versions[2]; s.twoPoolV2 == "" {
		return fail("%s has no available version 2", kindTwoPoolType)
	}
	if !s.secondRegion {
		return nil
	}
	return s.otherProject()
}

func otherProjectRecord(run, kubeContext string) string {
	return filepath.Join(run, "other-project-"+url.PathEscape(kubeContext)+"-uid")
}

// otherProject creates the project locked to the second region, or takes the
// one there, and checks it's in that region.
func (s *kindStack) otherProject() error {
	projects := "/v1/regions/global/organizations/" + kindOrg + "/projects"
	status, accepted, err := s.publishStatus("project "+kindOtherProject+" in "+kindOtherRegion, projects, map[string]any{
		"id": kindOtherProject, "displayName": "A project in the second region", "region": kindOtherRegion})
	if err != nil {
		return err
	}
	record := otherProjectRecord(s.run, s.ctx)
	if status == http.StatusCreated {
		var created struct {
			UID string `json:"uid"`
		}
		if json.Unmarshal(accepted, &created) != nil || created.UID == "" {
			return fail("the create response for project %s did not confirm its uid", kindOtherProject)
		}
		if writeErr := os.WriteFile(record, []byte(created.UID), 0o600); writeErr != nil {
			return fail("could not record the uid of project %s: %v", kindOtherProject, writeErr)
		}
	}
	code, out, err := call(s.admin, http.MethodGet, s.gw+projects+"/"+kindOtherProject, nil)
	var p struct {
		Region string
		UID    string `json:"uid"`
	}
	if err != nil || code != 200 || json.Unmarshal(out, &p) != nil {
		return fail("could not read project %s (HTTP %d)", kindOtherProject, code)
	}
	if p.Region != kindOtherRegion {
		return fail("project %s is in region %q, not %s. Delete it, then run this again", kindOtherProject, p.Region, kindOtherRegion)
	}
	if p.UID == "" {
		return fail("project %s has no uid, so the setup cannot prove it owns the project before a later cleanup", kindOtherProject)
	}
	recorded, readErr := os.ReadFile(record)
	if readErr != nil {
		return fail("refusing to reuse project %s without its prior ownership record", kindOtherProject)
	}
	if p.UID != strings.TrimSpace(string(recorded)) {
		return fail("refusing to reuse project %s because its uid does not match this setup's ownership record", kindOtherProject)
	}
	return nil
}

// dropSecondRegion deletes the project an earlier run locked to the second
// region, when this run doesn't ask for that region and the cluster already
// runs the API. It runs before the install, while the release still lists
// the region, since the source's provision step refuses a project locked to
// a region the stack doesn't serve.
func (s *kindStack) dropSecondRegion(ctx context.Context) error {
	if s.secondRegion || s.kubectl("get", "deploy", "--all-namespaces", "--field-selector", "metadata.name=compute", "-o", "name") == "" {
		return nil
	}
	if err := s.forward(ctx); err != nil {
		return err
	}
	var err error
	if s.admin, err = s.adminToken(); err != nil {
		return err
	}
	return s.dropOtherProject()
}

// dropOtherProject deletes the project an earlier run locked to the second
// region and waits until reading it answers 404, so neither the source's
// provision step nor stack-check finds it.
func (s *kindStack) dropOtherProject() error {
	project := "/v1/regions/global/organizations/" + kindOrg + "/projects/" + kindOtherProject
	record := otherProjectRecord(s.run, s.ctx)
	code, out, err := call(s.admin, http.MethodGet, s.gw+project, nil)
	switch {
	case err == nil && code == 404:
		_ = os.Remove(record)
		return nil
	case err != nil || code != 200:
		return fail("could not read project %s (HTTP %d)", kindOtherProject, code)
	}
	var p struct {
		Region string
		UID    string `json:"uid"`
	}
	recorded, readErr := os.ReadFile(record)
	if readErr != nil || len(strings.TrimSpace(string(recorded))) == 0 {
		return fail("could not prove this setup owns project %s because its recorded uid is unavailable", kindOtherProject)
	}
	if json.Unmarshal(out, &p) != nil || p.UID != strings.TrimSpace(string(recorded)) || p.Region != kindOtherRegion {
		return fail("refusing to delete project %s because its uid or region does not match this setup's ownership record", kindOtherProject)
	}
	code, out, err = call(s.admin, http.MethodDelete, s.gw+project, nil)
	if err != nil || (code != 200 && code != 202 && code != 204 && code != 404 && code != 409) {
		fmt.Fprintln(s.o.err, string(out[:min(len(out), 600)]))
		return fail("deleting project %s, which an earlier run made for the second region, answered %d (%v). To start clean: REAL_API_FRESH=1 make real-api-stack", kindOtherProject, code, err)
	}
	if testwait.Retry(context.Background(), 60, 0, func(_ int) (bool, time.Duration) {
		code, _, err = call(s.admin, http.MethodGet, s.gw+project, nil)
		return err == nil && code == 404, 2 * time.Second
	}) {
		_ = os.Remove(record)
		s.o.good("deleted project %s, which an earlier run made for the second region", kindOtherProject)
		return nil
	}
	return fail("project %s, which an earlier run made for the second region, is still there 2 minutes after its delete (HTTP %d). To start clean: REAL_API_FRESH=1 make real-api-stack", kindOtherProject, code)
}

// where finds the first region the API says holds projects, and the
// organization's project in it.
func (s *kindStack) where() error {
	code, out, err := call(s.admin, http.MethodGet, s.gw+"/v1/regions", nil)
	var regions struct {
		Regions []struct {
			ID            string
			HostsProjects bool
		}
	}
	if err != nil || code != 200 || json.Unmarshal(out, &regions) != nil {
		return fail("could not list the stack's regions (HTTP %d)", code)
	}
	for _, r := range regions.Regions {
		if r.HostsProjects && r.ID != kindOtherRegion {
			s.region = r.ID
			break
		}
	}
	if s.region == "" {
		return errors.New("the stack lists no region that holds projects")
	}
	code, out, err = call(s.admin, http.MethodGet, s.gw+"/v1/regions/global/organizations/"+kindOrg+"/projects", nil)
	var projects struct{ Projects []struct{ ID, Region string } }
	if err != nil || code != 200 || json.Unmarshal(out, &projects) != nil {
		return fail("could not list organization %s's projects (HTTP %d)", kindOrg, code)
	}
	for _, p := range projects.Projects {
		if p.Region == s.region {
			s.project = p.ID
			break
		}
	}
	if s.project == "" {
		return fail("organization %s has no project in region %s. Read %s", kindOrg, s.region, filepath.Join(s.logs, "provision.log"))
	}
	return nil
}

// adminToken signs in as the manifest's administrator through the mock
// identity provider, once a run.
func (s *kindStack) adminToken() (string, error) {
	var values any
	out, err := exec.Command("helm", "--kube-context", s.ctx, "-n", s.srcVar("KIND_NAMESPACE"), "get", "values", s.srcVar("KIND_RELEASE_NAME"), "-a", "-o", "json").Output()
	if err == nil {
		err = json.Unmarshal(out, &values)
	}
	client := signinClient(values, s.adminKind)
	if client == "" {
		return "", fail("could not read the sign-in client for %s users from the installed chart's values (%v). The stack setup needs updating for the API's version", s.adminKind, err)
	}
	code, body, err := call("", http.MethodPost, s.auth+"/v1/regions/global/auth/login/initiate",
		map[string]string{"email": s.adminEmail, "redirectUri": "http://localhost:8083/auth/complete", "clientId": client})
	switch {
	case err == nil && code == 200:
	case code == 429:
		return "", fail("the sign-in for %s answered 429. Wait a minute, then run this again", s.adminEmail)
	default:
		return "", fail("could not start a sign-in for %s at %s (HTTP %d). Read %s: the provisioning seeds the user", s.adminEmail, s.auth, code, filepath.Join(s.logs, "provision.log"))
	}
	var initiated struct{ AuthorizationURL string }
	if json.Unmarshal(body, &initiated) != nil || initiated.AuthorizationURL == "" {
		return "", errors.New("the sign-in answer carried no authorizationUrl")
	}
	// The mock identity provider redirects back with the token in a Location.
	if tok := tokenFromRedirects(regexp.MustCompile(`^https?://[^/]*`).ReplaceAllLiteralString(initiated.AuthorizationURL, s.mock)); tok != "" {
		return tok, nil
	}
	return "", fail("the mock identity provider gave no token for %s. Check the forward to %s", s.adminEmail, s.mock)
}

// tokenFromRedirects follows start's redirects, five at most, and returns the
// access_token the first Location carries in its query or fragment.
func tokenFromRedirects(start string) string {
	var token string
	c := http.Client{Timeout: 20 * time.Second, Transport: ownPool(), CheckRedirect: func(req *http.Request, via []*http.Request) error {
		for _, part := range []string{req.URL.RawQuery, req.URL.Fragment} {
			if q, err := url.ParseQuery(part); err == nil && q.Get("access_token") != "" {
				token = q.Get("access_token")
				return http.ErrUseLastResponse
			}
		}
		if len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := c.Get(start)
	if err == nil {
		_ = resp.Body.Close()
	}
	return token
}

// signinClient is the sign-in client the installed chart's values name for a
// principal type: the first principalAudiences map that has it.
func signinClient(v any, kind string) string {
	switch v := v.(type) {
	case map[string]any:
		if pa, ok := v["principalAudiences"].(map[string]any); ok {
			if c, ok := pa[kind].(string); ok && c != "" {
				return c
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if c := signinClient(v[k], kind); c != "" {
				return c
			}
		}
	case []any:
		for _, e := range v {
			if c := signinClient(e, kind); c != "" {
				return c
			}
		}
	}
	return ""
}

// mint is a token for a service account, or "" when the stack refuses it. A
// credential gets ten mints a minute, so a 429 is waited out as Retry-After
// asks, twice at most, rather than taken as a broken credential.
func (s *kindStack) mint(id, secret string) string {
	var token string
	testwait.Retry(context.Background(), 3, 0, func(attempt int) (bool, time.Duration) {
		code, out, err := call("", http.MethodPost, s.gw+"/v1/regions/global/auth/token",
			map[string]string{"grant_type": "client_credentials", "client_id": id, "client_secret": secret})
		var minted struct {
			AccessToken string `json:"access_token"`
		}
		if err == nil && code == 200 && json.Unmarshal(out, &minted) == nil {
			token = minted.AccessToken
			return true, 0
		}
		if code != 429 || attempt == 3 {
			s.o.note("the token request to %s answered %d", s.gw, code)
			return true, 0
		}
		return false, 61 * time.Second
	})
	return token
}

// credentialsWork is whether both credentials mint, and the project's can
// read the project's clusters.
func (s *kindStack) credentialsWork(c [4]string) bool {
	if slices.Contains(c[:], "") {
		return false
	}
	tok := s.mint(c[0], c[1])
	if tok == "" {
		return false
	}
	if code, _, err := call(tok, http.MethodGet, s.gw+"/v1/regions/"+s.region+"/projects/"+s.project+"/compute/clusters", nil); err != nil || code != 200 {
		return false
	}
	return s.mint(c[2], c[3]) != ""
}

// envFileCredentials are the env file's four credential values, read as
// data, never run.
func (s *kindStack) envFileCredentials() [4]string {
	var c [4]string
	raw, err := os.ReadFile(s.envFile)
	if err != nil {
		return c
	}
	for i, name := range []string{envVar("CLIENT_ID"), envVar("CLIENT_SECRET"), "REAL_API_ORG_CLIENT_ID", "REAL_API_ORG_CLIENT_SECRET"} {
		c[i] = envFileValue(string(raw), name)
	}
	return c
}

func envFileValue(raw, name string) string {
	for _, l := range strings.Split(raw, "\n") {
		if k, v, _ := strings.Cut(strings.TrimPrefix(l, "export "), "="); k == name {
			return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(v, "'"), "'"), `'"'"'`, "'")
		}
	}
	return ""
}

// serviceAccount creates the service account, or takes the one there, and
// issues it a credential, which it returns.
func (s *kindStack) serviceAccount(id, scope, scopeID string, roles []string) (string, string, error) {
	base := s.gw + "/v1/regions/global/organizations/" + kindOrg + "/iam/service-accounts"
	code, out, err := call(s.admin, http.MethodPost, base, map[string]any{"id": id, "displayName": id, "scope": scope, "scopeId": scopeID, "roles": roles})
	if err == nil && code == 409 {
		if code, out, err = call(s.admin, http.MethodGet, base+"/"+id, nil); err != nil || code != 200 {
			return "", "", fail("could not read service account %s (HTTP %d)", id, code)
		}
	} else if err != nil || (code != 200 && code != 201) {
		fmt.Fprintln(s.o.err, string(out[:min(len(out), 600)]))
		return "", "", fail("creating service account %s answered %d", id, code)
	}
	var sa struct{ ClientID string }
	if json.Unmarshal(out, &sa) != nil || sa.ClientID == "" {
		return "", "", fail("service account %s has no clientId", id)
	}
	code, out, err = call(s.admin, http.MethodPost, base+"/"+id+"/credentials", map[string]any{})
	var cred struct{ ClientSecret string }
	if err != nil || (code != 200 && code != 201) {
		return "", "", fail("issuing a credential for %s answered %d. A service account holds five at most; to start clean: REAL_API_FRESH=1 make real-api-stack", id, code)
	}
	if json.Unmarshal(out, &cred) != nil || cred.ClientSecret == "" {
		return "", "", fail("the credential for %s came back with no secret", id)
	}
	s.o.good("service account %s, roles %s", id, strings.Join(roles, ", "))
	return sa.ClientID, cred.ClientSecret, nil
}

// kindReleaseClients is how many service accounts the release checks take
// turns with. The API gives each one ten tokens a minute, and its gateway gives
// one address 120, so more accounts wouldn't help.
const kindReleaseClients = 12

var (
	kindProjectRoles = []string{"compute-admin", "credentials-admin"}
	kindOrgRoles     = []string{"compute-admin", "organizations-admin", "iam-viewer"}
)

// releaseClients returns the project's and the organization's extra service
// accounts as JSON. It keeps the env file's while they work.
func (s *kindStack) releaseClients() (project, organization string, err error) {
	if raw, readErr := os.ReadFile(s.envFile); readErr == nil {
		project, organization = envFileValue(string(raw), "REAL_API_PROJECT_CLIENTS"), envFileValue(string(raw), "REAL_API_ORG_CLIENTS")
		if s.clientsWork(project) && s.clientsWork(organization) {
			return project, organization, nil
		}
	}
	if project, err = s.makeClients(kindProjectSA, "project", s.project, kindProjectRoles); err != nil {
		return "", "", err
	}
	organization, err = s.makeClients(kindOrgSA, "organization", kindOrg, kindOrgRoles)
	return project, organization, err
}

func (s *kindStack) makeClients(id, scope, scopeID string, roles []string) (string, error) {
	clients := make([]kindclients.Client, kindReleaseClients)
	for i := range clients {
		var err error
		if clients[i].ID, clients[i].Secret, err = s.serviceAccount(fmt.Sprintf("%s-%d", id, i+1), scope, scopeID, roles); err != nil {
			return "", err
		}
	}
	raw, err := json.Marshal(clients)
	return string(raw), err
}

func (s *kindStack) clientsWork(raw string) bool {
	clients, err := kindclients.Parse(raw)
	if err != nil || len(clients) != kindReleaseClients {
		return false
	}
	return !slices.ContainsFunc(clients, func(c kindclients.Client) bool { return s.mint(c.ID, c.Secret) == "" })
}

func (s *kindStack) credentials(context.Context) error {
	s.o.step("Service accounts")
	c := s.envFileCredentials()
	if s.credentialsWork(c) {
		s.o.good("the credentials in %s still work", s.envFile)
		return s.writeEnvFile(c)
	}
	var err error
	if c[0], c[1], err = s.serviceAccount(kindProjectSA, "project", s.project, kindProjectRoles); err != nil {
		return err
	}
	if c[2], c[3], err = s.serviceAccount(kindOrgSA, "organization", kindOrg, kindOrgRoles); err != nil {
		return err
	}
	if !s.credentialsWork(c) {
		return errors.New("the new credentials don't work. Run this again; if it fails the same way, start clean: REAL_API_FRESH=1 make real-api-stack")
	}
	return s.writeEnvFile(c)
}

// envLine is an export line that sources back to v whatever it holds: single
// quotes, each ' in it closed, written as "'" and reopened.
func envLine(name, v string) string {
	return "export " + name + "='" + strings.ReplaceAll(v, "'", `'"'"'`) + "'\n"
}

// writeEnvFile writes the env file whole, every run, so a changed setting
// never outlives the run that changed it. Only the credentials carry over. A
// directory it makes is private; one that's already there is left as it is.
func (s *kindStack) writeEnvFile(c [4]string) error {
	projectClients, orgClients, err := s.releaseClients()
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.envFile)
	if _, err := os.Stat(dir); err != nil {
		if err := privateDir(dir); err != nil {
			return err
		}
	}
	var b strings.Builder
	b.WriteString("# Written by make real-api-stack for make real-api-check. Holds secrets.\n")
	for _, kv := range [][2]string{
		{envVar("ENDPOINT"), s.gw}, {envVar("REGION"), s.region}, {envVar("PROJECT"), s.project},
		{envVar("CLIENT_ID"), c[0]}, {envVar("CLIENT_SECRET"), c[1]}, {"REAL_API_ORG_CLIENT_ID", c[2]}, {"REAL_API_ORG_CLIENT_SECRET", c[3]},
		{"REAL_API_CLUSTER_TYPE", kindClusterType}, {"REAL_API_WALKTHROUGH_GAPS", kindGapsNamed}, {"REAL_API_KUBE_CONTEXT", s.ctx},
		{"REAL_API_TWO_POOL_CLUSTER_TYPE", kindTwoPoolType}, {"REAL_API_TWO_POOL_VERSION_2", s.twoPoolV2},
		{"REAL_API_CONTROL_PLANE_POOL", kindControlPlane}, {"KIND_NAMESPACE", s.srcVar("KIND_NAMESPACE")},
		{"REAL_API_PROJECT_CLIENTS", projectClients}, {"REAL_API_ORG_CLIENTS", orgClients},
	} {
		b.WriteString(envLine(kv[0], kv[1]))
	}
	if s.secondRegion {
		b.WriteString(envLine("REAL_API_OTHER_REGION", kindOtherRegion) + envLine("REAL_API_OTHER_PROJECT", kindOtherProject))
	} else {
		b.WriteString("unset REAL_API_OTHER_REGION REAL_API_OTHER_PROJECT\n")
	}
	b.WriteString("unset " + envVar("API_KEY") + "\n")
	if err := os.WriteFile(s.envFile+".new", []byte(b.String()), 0o600); err != nil {
		return fail("could not write %s: %v", s.envFile, err)
	}
	if err := os.Rename(s.envFile+".new", s.envFile); err != nil {
		return fail("could not write %s: %v", s.envFile, err)
	}
	if err := os.Chmod(s.envFile, 0o600); err != nil {
		return fail("could not make %s private: %v", s.envFile, err)
	}
	s.o.good("wrote %s, mode 600", s.envFile)
	return nil
}

// make real-api-stack takes an API source whose HEAD is the tag's commit,
// whatever other tag is on it, and refuses one past the tag. REAL_API_FRESH=1
// deletes only a kind cluster the setup made, and the setup refuses a
// cluster it didn't make that runs no platform API. The values it installs
// with list a second region only with REAL_API_SECOND_REGION=1. The source's
// make stops each run at the first install step, and the other tools are
// stubs.
func TestRealAPIStackInputs(t *testing.T) {
	repo, src := newTree(t), t.TempDir()
	for name, body := range map[string]string{
		"Makefile":               "HELM_UMBRELLA = chart\nKIND_VALUES ?= $(HELM_UMBRELLA)/values-kind.yaml\nkind-install:\n\t@true\nhelm-dep-build:\n\t@echo \"the test's source stops here\" >&2; exit 1\n",
		"chart/Chart.yaml":       "name: chart\n",
		"chart/values-kind.yaml": "{}\n",
		"env/manifest.yaml":      "users:\n  - id: usr-kind-admin\n    email: admin@kind.test\n    principalType: operator\npolicies:\n  - role: r\n",
	} {
		write(t, filepath.Join(src, name), body)
	}
	commit := func(args ...string) {
		gitIn(t, src, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	}
	gitIn(t, src, "init", "-q")
	gitIn(t, src, "add", "-A")
	commit("commit", "-q", "-m", "tagged")
	commit("tag", "v1.3.0-rc.5")
	// Another tag on the same commit, which git describe prefers.
	commit("tag", "-a", "-m", "other", "aa-other")
	bin, deleted := t.TempDir(), filepath.Join(t.TempDir(), "deleted")
	for _, tool := range []string{"helm", "docker"} {
		stub(t, bin, tool, `echo "`+tool+` must not run" >&2; exit 1`)
	}
	stub(t, bin, "kind", `case "$*" in
  "get clusters") [ -z "$STUB_CLUSTER" ] || echo "$STUB_CLUSTER" ;;
  "delete cluster --name "*) echo "$*" >> "`+deleted+`" ;;
  *) echo "kind $* must not run" >&2; exit 1 ;;
esac`)
	stub(t, bin, "kubectl", `case "$*" in
  *"get configmap real-api-kind-setup -o json") [ -z "$STUB_MARKER_ERROR" ] || exit 1; printf '%s' "$STUB_MARKER" ;;
  *"jsonpath={.data.made-by}") printf '%s' "$STUB_MADE" ;;
  *"jsonpath={.data.reused}") printf '%s' "$STUB_REUSED" ;;
  *"get deploy"*) [ -z "$STUB_COMPUTE" ] || echo deployment.apps/compute ;;
  *) echo "kubectl $* must not run" >&2; exit 1 ;;
esac`)
	setup := func(kv ...string) string {
		t.Helper()
		clean(t, append([]string{"PATH", bin + ":" + os.Getenv("PATH"), "REAL_API_SOURCE", src, "STUB_CLUSTER", "", "STUB_MADE", "", "STUB_REUSED", "", "STUB_MARKER", "", "STUB_MARKER_ERROR", "", "STUB_COMPUTE", ""}, kv...)...)
		_ = os.Remove(deleted)
		var out bytes.Buffer
		if err := buildStack(context.Background(), newOutput(&out, &out), repo); err == nil {
			t.Fatalf("setup %v passed:\n%s", kv, out.String())
		} else {
			out.WriteString(err.Error())
		}
		return out.String()
	}
	reachedInstall := func(what, out string) {
		t.Helper()
		if !strings.Contains(out, "API source at v1.3.0-rc.5") || !strings.Contains(out, "helm-deps failed") {
			t.Errorf("%s: didn't reach the install:\n%s", what, out)
		}
	}
	reachedInstall("a source at the tag, with another tag on its commit", setup())
	commit("commit", "-q", "--allow-empty", "-m", "later")
	if out := setup(); !regexp.MustCompile(`is at [0-9a-f]+, not at v1\.3\.0-rc\.5`).MatchString(out) {
		t.Errorf("a source past the tag: not refused:\n%s", out)
	}
	gitIn(t, src, "checkout", "-q", "v1.3.0-rc.5")
	checkStackFreshBehavior(t, setup, reachedInstall, deleted)

	overlay := filepath.Join(repo, ".live", "real-api-kind", "values.yaml")
	for _, c := range []struct {
		flag, want string
	}{{"", ""}, {"0", ""}, {"1", "  regions: global local local-2\n"}} {
		out := setup("REAL_API_SECOND_REGION", c.flag)
		reachedInstall("REAL_API_SECOND_REGION="+c.flag, out)
		values := readText(overlay)
		if regions := regexp.MustCompile(`(?m)^ *regions:.*\n`).FindString(values); regions != c.want || !strings.Contains(values, "imageTag: v1.3.0-rc.5") {
			t.Errorf("REAL_API_SECOND_REGION=%q: installs with regions %q, want %q:\n%s", c.flag, regions, c.want, values)
		}
	}
}

func TestOtherProjectRequiresCreationOrMatchingOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		status                 int
		recordedUID, wantError string
	}{
		{"created", http.StatusCreated, "", ""},
		{"created then replaced", http.StatusCreated, "uid-created", "does not match"},
		{"repeat without a record", http.StatusOK, "", "ownership record"},
		{"conflict without a record", http.StatusConflict, "", "ownership record"},
		{"conflict with another uid", http.StatusConflict, "uid-other", "does not match"},
		{"repeat with a matching record", http.StatusOK, "uid-live", ""},
		{"conflict with a matching record", http.StatusConflict, "uid-live", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					w.WriteHeader(tc.status)
					if tc.status == http.StatusCreated {
						uid := cmp.Or(tc.recordedUID, "uid-live")
						_, _ = fmt.Fprintf(w, `{"uid":%q,"region":%q}`, uid, kindOtherRegion)
					}
					return
				}
				if encodeErr := json.NewEncoder(w).Encode(map[string]any{"uid": "uid-live", "region": kindOtherRegion}); encodeErr != nil {
					t.Errorf("writing test response: %v", encodeErr)
				}
			}))
			defer server.Close()
			run := t.TempDir()
			if tc.recordedUID != "" {
				write(t, otherProjectRecord(run, ""), tc.recordedUID)
			}
			var out bytes.Buffer
			s := &kindStack{gw: server.URL, admin: "token", run: run, o: newOutput(&out, &out)}
			err := s.otherProject()
			if tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("otherProject error = %v, want one containing %q", err, tc.wantError)
			}
			if tc.wantError == "" && err != nil {
				t.Fatalf("otherProject failed: %v", err)
			}
			recorded, readErr := os.ReadFile(otherProjectRecord(run, ""))
			if tc.wantError == "" && (readErr != nil || string(recorded) != "uid-live") {
				t.Errorf("ownership record = %q, %v, want uid-live", recorded, readErr)
			}
		})
	}
}

func TestOtherProjectRetriesRead(t *testing.T) {
	created, read := false, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && !created:
			created = true
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"uid":"uid-created","region":%q}`, kindOtherRegion)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusConflict)
		case !read:
			read = true
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprintf(w, `{"uid":"uid-created","region":%q}`, kindOtherRegion)
		}
	}))
	t.Cleanup(server.Close)
	var out bytes.Buffer
	s := &kindStack{gw: server.URL, admin: "token", run: t.TempDir(), o: newOutput(&out, &out)}
	if err := s.otherProject(); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("initial read error = %v, want 503", err)
	}
	if err := s.otherProject(); err != nil {
		t.Fatalf("setup could not confirm the already created project: %v", err)
	}
}

func TestOtherProjectStackRecords(t *testing.T) {
	run := t.TempDir()
	var out bytes.Buffer
	makeStack := func(name string) *kindStack {
		deleted := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost:
				w.WriteHeader(http.StatusCreated)
			case r.Method == http.MethodDelete:
				deleted = true
				w.WriteHeader(http.StatusNoContent)
				return
			case deleted:
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprintf(w, `{"uid":%q,"region":%q}`, name, kindOtherRegion)
		}))
		t.Cleanup(server.Close)
		return &kindStack{gw: server.URL, ctx: "kind-" + name, admin: "token", run: run, o: newOutput(&out, &out)}
	}
	first, second := makeStack("first"), makeStack("second")
	for _, s := range []*kindStack{first, second} {
		if err := s.otherProject(); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*kindStack{first, second} {
		if err := s.dropOtherProject(); err != nil {
			t.Errorf("%s lost its project ownership record: %v", s.ctx, err)
		}
	}
}

func TestDropOtherProjectChecksOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		liveUID, region      string
		recordedUID          string
		wantDelete, wantFail bool
	}{
		{"matching owner", "uid-own", kindOtherRegion, "uid-own", true, false},
		{"unrelated UID", "uid-other", kindOtherRegion, "uid-own", false, true},
		{"wrong region", "uid-own", "local-1", "uid-own", false, true},
		{"no ownership record", "uid-own", kindOtherRegion, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := false
			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method)
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					if deleted {
						w.WriteHeader(http.StatusNotFound)
						if encodeErr := json.NewEncoder(w).Encode(map[string]any{"error": "gone"}); encodeErr != nil {
							t.Errorf("writing test response: %v", encodeErr)
						}
						return
					}
					if encodeErr := json.NewEncoder(w).Encode(map[string]any{"uid": tc.liveUID, "region": tc.region}); encodeErr != nil {
						t.Errorf("writing test response: %v", encodeErr)
					}
				case http.MethodDelete:
					deleted = true
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			run := t.TempDir()
			if tc.recordedUID != "" {
				write(t, otherProjectRecord(run, ""), tc.recordedUID)
			}
			var out bytes.Buffer
			s := &kindStack{gw: server.URL, admin: "token", run: run, o: newOutput(&out, &out)}
			err := s.dropOtherProject()
			if (err != nil) != tc.wantFail {
				t.Errorf("dropOtherProject error = %v, want failure %v", err, tc.wantFail)
			}
			if deleted != tc.wantDelete {
				t.Errorf("deleted project = %v, want %v, calls %v", deleted, tc.wantDelete, calls)
			}
		})
	}
}

// ownPool is a connection pool for one client, so nothing else in the
// process can close a connection under a request of the stack setup's.
func ownPool() *http.Transport { return &http.Transport{Proxy: http.ProxyFromEnvironment} }

func (s *kindStack) makeRunDirectories() error {
	for _, d := range []string{filepath.Join(s.repo, ".live"), s.run} {
		if err := privateDir(d); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.logs, 0o700); err != nil {
		return err
	}
	return nil
}

func (s *kindStack) checkSourceTag() error {
	// The tag's commit, not a tag name read off HEAD, which could be another
	// tag on the same commit.
	want, err := recordGitOutput(s.src, exec.Command("git", "rev-parse", "--quiet", "--verify", "refs/tags/"+s.version+"^{commit}"))
	if err != nil {
		return fail("%s has no tag %s, which %s names. Run: git -C %s fetch --tags && git -C %s checkout %s", s.src, s.version, apiVersionFile, s.src, s.src, s.version)
	}
	have, err := recordGitOutput(s.src, exec.Command("git", "rev-parse", "HEAD"))
	if err != nil {
		return fail("could not read %s's HEAD", s.src)
	}
	if have != want {
		return fail("%s is at %s, not at %s, which %s names. Run: git -C %s checkout %s", s.src, strings.TrimSpace(have)[:min(12, len(strings.TrimSpace(have)))], s.version, apiVersionFile, s.src, s.version)
	}
	if dirty, derr := recordGitOutput(s.src, exec.Command("git", "status", "--porcelain", "--untracked-files=no")); derr != nil || dirty != "" {
		return fail("%s has local changes. The stack has to run the API as tagged; commit or drop them first", s.src)
	}
	return nil
}

func (s *kindStack) readSourceManifest() error {
	// The kind manifest the stack extends: the one YAML file in the source
	// that declares the administrator and its policies.
	cmd := exec.Command("git", "grep", "-l", "--all-match", "-e", "^users:$", "-e", "^policies:$", "-e", "^  - id: "+kindAdminID+"$", "--", "*.yaml", "*.yml")
	var rawFiles []byte
	err := execpath.Pin(cmd)
	if err == nil {
		cmd.Dir = s.src
		cmd.Env = withoutGitRepoEnv(os.Environ())
		rawFiles, err = cmd.Output()
	}
	found := string(rawFiles)
	if files := strings.Fields(found); err != nil || len(files) != 1 {
		return fail("%s has %d manifests declaring %s with policies, not one. The stack setup needs updating for the API's version", s.src, len(files), kindAdminID)
	}
	s.manifest = filepath.Join(s.src, strings.TrimSpace(found))
	raw, err := os.ReadFile(s.manifest)
	if err != nil {
		return err
	}
	s.adminEmail, s.adminKind = manifestField(string(raw), "email"), manifestField(string(raw), "principalType")
	if s.adminEmail == "" || s.adminKind == "" {
		return fail("could not read %s's email and principal type from %s. The stack setup needs updating for the API's version", kindAdminID, s.manifest)
	}
	s.chart, s.vals = filepath.Join(s.src, s.srcVar("HELM_UMBRELLA")), filepath.Join(s.src, s.srcVar("KIND_VALUES"))
	if _, err := os.Stat(filepath.Join(s.chart, "Chart.yaml")); err != nil {
		return errors.New("the source's HELM_UMBRELLA and KIND_VALUES make variables don't name a chart and its kind values. The stack setup needs updating for the API's version")
	}
	if _, err := os.Stat(s.vals); err != nil {
		return errors.New("the source's HELM_UMBRELLA and KIND_VALUES make variables don't name a chart and its kind values. The stack setup needs updating for the API's version")
	}
	return nil
}

func checkStackFreshBehavior(t *testing.T, setup func(...string) string, reachedInstall func(string, string), deleted string) {
	t.Helper()
	own := `{"data":{"made-by":"make real-api-stack","reused":"false"}}`
	for _, kv := range [][]string{{"STUB_COMPUTE", "1"}, {"STUB_MADE", "make real-api-stack", "STUB_REUSED", "true",
		"STUB_MARKER", `{"data":{"made-by":"make real-api-stack","reused":"true"}}`}} {
		out := setup(append([]string{"STUB_CLUSTER", "k0rdent-rc5", "REAL_API_FRESH", "1"}, kv...)...)
		if _, err := os.Stat(deleted); err == nil || !strings.Contains(out, "REAL_API_FRESH=1 deletes only a kind cluster make real-api-stack made") {
			t.Errorf("REAL_API_FRESH=1 with a cluster it didn't make (%v): not refused:\n%s", kv, out)
		}
	}
	for _, tc := range []struct {
		name   string
		marker string
		kv     []string
	}{
		{"wrong creator", `{"data":{"made-by":"someone else","reused":"false"}}`, nil},
		{"missing reused", `{"data":{"made-by":"make real-api-stack"}}`, nil},
		{"invalid JSON", `{`, nil},
		{"unreadable marker", own, []string{"STUB_MARKER_ERROR", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := append([]string{"STUB_CLUSTER", "k0rdent-rc5", "REAL_API_FRESH", "1",
				"STUB_MADE", "make real-api-stack", "STUB_REUSED", "false", "STUB_MARKER", tc.marker}, tc.kv...)
			out := setup(kv...)
			if _, err := os.Stat(deleted); err == nil {
				t.Errorf("%s allowed kind deletion:\n%s", tc.name, out)
			}
		})
	}
	out := setup("STUB_CLUSTER", "k0rdent-rc5", "REAL_API_FRESH", "1", "STUB_MADE", "make real-api-stack",
		"STUB_REUSED", "false", "STUB_MARKER", own)
	reachedInstall("REAL_API_FRESH=1 with its own cluster and an explicit reused=false marker", out)
	if b := []byte(readText(deleted)); string(b) != "delete cluster --name k0rdent-rc5\n" {
		t.Errorf("REAL_API_FRESH=1 with its own cluster: not deleted:\n%s", out)
	}
	if out := setup("STUB_CLUSTER", "k0rdent-rc5"); !strings.Contains(out, "make real-api-stack didn't make it, and it runs no platform API") {
		t.Errorf("a cluster it didn't make, running no API: not refused:\n%s", out)
	}
}
