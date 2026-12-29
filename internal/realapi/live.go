package realapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const mayStillExist = " may still exist"

type liveConfig struct {
	endpoint, region, project, host string
	cred                            k0rdent.Credential
	credKind, projectSays           string
}

func readLiveConfig(preflight bool) (liveConfig, error) {
	c := liveConfig{endpoint: getenv("ENDPOINT"), region: getenv("REGION"), project: getenv("PROJECT")}
	if c.endpoint == "" {
		return c, fail("%s is not set. It is the API base URL, scheme and host only, for example http://localhost:8000", envVar("ENDPOINT"))
	}
	if !encrypted(c.endpoint) {
		return c, fail("%s is %s, and the credential goes in the body of the token request.\n\n   Use https. http is accepted only for localhost or a loopback IP, which is\n   where a kind stack and the local fake run. The provider refuses the same", envVar("ENDPOINT"), c.endpoint)
	}
	if c.region == "" && !preflight {
		return c, fail("%s is not set. Run 'make live-preflight' to list the region ids this landscape serves", envVar("REGION"))
	}
	org, named := os.Getenv("TF_VAR_organization_id"), os.Getenv("TF_VAR_project_id")
	switch {
	case org != "":
		c.projectSays = "a new one in " + org
		if named != "" {
			c.projectSays += ", named " + named
		}
		c.projectSays += ", deleted at the end"
	case named != "":
		c.projectSays = named
	case c.project != "":
		c.projectSays = c.project
	case preflight:
		c.projectSays = notChosenYet
	default:
		return c, fail("no project. Pick one of:\n\n   %s=<id>              build in an existing project\n   TF_VAR_organization_id=<org id>   let the run make its own project and delete it\n\n   'make live-preflight' lists the organizations and projects this credential can see", envVar("PROJECT"))
	}
	var err error
	c.cred, c.credKind, err = credential()
	c.host = host(c.endpoint)
	return c, err
}

func listAll(ctx context.Context, key string, call func(context.Context, int) (*http.Response, error)) ([]map[string]any, error) {
	return readCatalog(ctx, key, call, get)
}

func readCatalog(ctx context.Context, key string, call func(context.Context, int) (*http.Response, error),
	read func(context.Context, func(context.Context) (*http.Response, error)) ([]byte, error)) ([]map[string]any, error) {
	var all []map[string]any
	var expected *int
	for range 50 {
		body, err := read(ctx, func(ctx context.Context) (*http.Response, error) { return call(ctx, len(all)) })
		if err != nil {
			return all, err
		}
		page, total, err := catalogPage(body, key)
		if err != nil && emptyOptionalList(body, key) {
			return all, nil
		}
		if err != nil {
			return all, err
		}
		all = append(all, page...)
		if total != nil {
			expected = total
		}
		if expected == nil && len(page) == 0 {
			return all, nil
		}
		if expected != nil {
			switch {
			case len(all) == *expected:
				return all, nil
			case len(all) > *expected:
				return all, fail("catalog %s returned %d rows, more than the reported total %d", key, len(all), *expected)
			case len(page) == 0:
				return all, fail("catalog %s ended after %d of %d reported rows", key, len(all), *expected)
			}
		}
	}
	return all, fail("catalog %s did not end after 50 pages", key)
}

func rows(body []byte, key string) ([]map[string]any, error) {
	r, _, err := catalogPage(body, key)
	return r, err
}

func catalogPage(body []byte, key string) ([]map[string]any, *int, error) {
	var page map[string]json.RawMessage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, nil, err
	}
	r, err := decodeList[map[string]any](page, key)
	if err != nil {
		return nil, nil, err
	}
	var total *int
	if raw, ok := page["totalCount"]; ok && string(raw) != "null" {
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, nil, fmt.Errorf("totalCount: %w", err)
		}
		total = &n
	}
	return r, total, nil
}

func decodeList[T any](page map[string]json.RawMessage, key string) ([]T, error) {
	raw, ok := page[key]
	if !ok {
		return nil, fmt.Errorf("response has no %s list", key)
	}
	var list []T
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if list == nil && key != "clusters" && key != "instanceGroups" {
		return nil, fmt.Errorf("%s is null, want an array", key)
	}
	return list, nil
}

func emptyOptionalList(body []byte, key string) bool {
	if !slices.Contains([]string{"organizations", "projects", "fileStores"}, key) {
		return false
	}
	var page map[string]json.RawMessage
	if json.Unmarshal(body, &page) != nil {
		return false
	}
	if _, present := page[key]; present {
		return false
	}
	var next string
	if raw, ok := page["nextPageToken"]; ok && (json.Unmarshal(raw, &next) != nil || next != "") {
		return false
	}
	var total int64
	if raw, ok := page["totalCount"]; ok && (json.Unmarshal(raw, &total) != nil || total != 0) {
		return false
	}
	return true
}

func pageOf(offset int) (*k0rdent.Offset, *k0rdent.Limit, error) {
	if offset < 0 || offset > math.MaxInt32 {
		return nil, nil, fail("catalog page offset %d is outside the API range", offset)
	}
	o, l := k0rdent.Offset(offset), k0rdent.Limit(100)
	return &o, &l, nil
}

func field(row map[string]any, k string) string {
	if v, ok := row[k]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

const defaultPreflightTokenTimeout = 30 * time.Second

func livePreflight(ctx context.Context, o *output, repo string) error {
	return livePreflightWithTimeout(ctx, o, repo, defaultPreflightTokenTimeout)
}

func livePreflightWithTimeout(ctx context.Context, o *output, repo string, tokenTimeout time.Duration) error {
	bin, err := terraformBin()
	if err != nil {
		return err
	}
	c, err := readLiveConfig(true)
	if err != nil {
		return err
	}
	o.say("%s", o.bold("k0rdent AI Terraform provider, live preflight"))
	o.note("endpoint: %s", c.endpoint)
	o.note("region:   %s", cmp.Or(c.region, notChosenYet))
	o.note("project:  %s", c.projectSays)
	o.note("credential: %s", c.credKind)
	o.note("read-only: this creates nothing")

	api, err := c.preflightClient(ctx, o, tokenTimeout)
	if err != nil {
		return err
	}

	if err = preflightRegions(ctx, o, api); err != nil {
		return err
	}

	preflightOrganizationsAndProjects(ctx, o, api)
	if c.region == "" {
		o.say("\n%s. The credential works. Pick a region whose type is\n\"regional\" from the list above and run it again:\n\n   %s\n   %s\n", o.bold("PREFLIGHT PASS so far"),
			o.bold("export "+envVar("REGION")+"=<a regional id>"), o.bold("make live-preflight"))
		return nil
	}

	o.step("4/5  The cluster-type catalog for " + c.region)
	cts, err := listAll(ctx, "clusterTypes", func(ctx context.Context, n int) (*http.Response, error) {
		off, lim, pageErr := pageOf(n)
		if pageErr != nil {
			return nil, pageErr
		}
		return api.ListClusterTypes(ctx, c.region, &k0rdent.ListClusterTypesParams{Offset: off, Limit: lim})
	})
	if err != nil {
		return fail("could not list cluster types for region %s: %v", c.region, err)
	}
	o.say("   %d cluster type(s)", len(cts))
	for _, t := range cts[:min(10, len(cts))] {
		o.say("   %-28s %s", field(t, "id"), field(t, "status"))
	}
	if len(cts) == 0 {
		o.say("\n   An empty catalog is a PASS for this preflight: the call succeeded and\n   the credential was accepted. It does mean make live has nothing to\n   build a cluster from. See TESTING.md, \"Seed a cluster type\".")
	}
	if c.projectSays == notChosenYet {
		o.say("\n%s. Nothing was created. The plan needs a project, so pick\none from the lists above and run it again:\n\n   %s   the run makes its own project\n   %s    or builds in one you have\n", o.bold("PREFLIGHT PASS so far"),
			o.bold("export TF_VAR_organization_id=<org id>"), o.bold("export TF_VAR_project_id=<project id>"))
		return nil
	}

	return c.preflightPlan(ctx, o, repo, bin)
}

func (c liveConfig) preflightClient(ctx context.Context, o *output, tokenTimeout time.Duration) (*k0rdent.ClientWithResponses, error) {
	o.step("1/5  Mint an access token")
	anon, err := k0rdent.New(c.endpoint, k0rdent.WithTimeout(tokenTimeout))
	if err != nil {
		return nil, err
	}
	grant, err := c.cred.Grant()
	if err == nil {
		_, err = get(ctx, func(ctx context.Context) (*http.Response, error) { return anon.MintToken(ctx, grant) })
	}
	if err != nil {
		return nil, fail("the credential could not mint a token: %v\n\n   A 401 means a wrong client id, secret or API key. Prefer a service account.\n   A 429 means token requests are rate limited; wait a minute", err)
	}
	o.good("minted an access token")
	return client(c.endpoint, c.cred)
}

func preflightRegions(ctx context.Context, o *output, api *k0rdent.ClientWithResponses) error {
	o.step("2/5  GET /v1/regions, the region ids this landscape serves")
	body, err := get(ctx, func(ctx context.Context) (*http.Response, error) { return api.ListRegions(ctx) })
	var regions []map[string]any
	if err == nil {
		regions, err = rows(body, "regions")
	}
	if err != nil {
		return fail("could not list regions: %v", err)
	}
	if len(regions) == 0 {
		o.say("   (none advertised)")
	}
	for _, r := range regions {
		o.say("   %-16s %s", field(r, "id"), field(r, "type"))
	}
	o.note(`the region attribute takes one whose type is "regional". "global" is the`)
	o.note("control-plane tier. The provider addresses it on its own and rejects it here.")

	return nil
}

func preflightOrganizationsAndProjects(ctx context.Context, o *output, api *k0rdent.ClientWithResponses) {
	o.step("3/5  The organizations and projects this credential can see")
	if orgs, lerr := listAll(ctx, "organizations", func(ctx context.Context, n int) (*http.Response, error) {
		off, lim, pageErr := pageOf(n)
		if pageErr != nil {
			return nil, pageErr
		}
		return api.ListOrganizations(ctx, &k0rdent.ListOrganizationsParams{Offset: off, Limit: lim})
	}); lerr != nil {
		o.warn("could not list organizations: %v", lerr)
	} else {
		o.say("   %d organization(s)", len(orgs))
		for _, r := range orgs[:min(10, len(orgs))] {
			o.say("   %-28s %s", field(r, "id"), field(r, "status"))
		}
	}
	if projects, lerr := listAll(ctx, "projects", func(ctx context.Context, n int) (*http.Response, error) {
		off, lim, pageErr := pageOf(n)
		if pageErr != nil {
			return nil, pageErr
		}
		return api.ListProjects(ctx, &k0rdent.ListProjectsParams{Offset: off, Limit: lim})
	}); lerr != nil {
		o.warn("could not list projects: %v", lerr)
	} else {
		o.say("   %d project(s)", len(projects))
		for _, p := range projects[:min(10, len(projects))] {
			o.say("   %-28s org %-20s region %-14s %s", field(p, "id"), field(p, "organizationId"), cmp.Or(field(p, "region"), "-"), field(p, "status"))
		}
	}
	o.note("%s takes a project id from this list. TF_VAR_organization_id takes an", envVar("PROJECT"))
	o.note("organization id instead, and the run makes and deletes its own project there.")
}

func (c liveConfig) preflightPlan(ctx context.Context, o *output, repo string, bin execpath.TerraformCLI) error {
	o.step("5/5  terraform plan, the provider's own read path")
	o.note("a plan reads the data sources and proposes a create. It applies nothing.")
	planDir := filepath.Join(repo, ".live", "preflight")
	if removeErr := os.RemoveAll(planDir); removeErr != nil {
		return removeErr
	}
	if privateErr := privateDir(planDir); privateErr != nil {
		return privateErr
	}
	if copyErr := os.CopyFS(planDir, os.DirFS(filepath.Join(repo, "examples", "live"))); copyErr != nil {
		return copyErr
	}
	l, err := newLiveIn(ctx, o, repo, bin, planDir, filepath.Join(repo, ".live", "preflight-run"))
	if err != nil {
		return err
	}
	switch code := l.tf(ctx, l.out(), tfAction{operation: tfPlan, detailed: true, vars: tfVariables{clusterName: cmp.Or(os.Getenv("LIVE_CLUSTER"), "tf-live-preflight")}}); code {
	case 0:
		o.good("plan succeeded and proposes nothing")
	case 2:
		o.good("plan succeeded and proposes a create, as expected. Nothing was applied")
	default:
		return fail("terraform plan failed with exit %d", code)
	}
	o.say("\n%s, against %s. Nothing was created.\n\nThe lifecycle is: %s\n", o.bold("PREFLIGHT PASS"), c.host, o.bold("LIVE_CONFIRM="+c.host+" make live"))
	return nil
}

const (
	terraformStateFile         = "terraform.tfstate"
	terraformStateBackupFile   = "terraform.tfstate.backup"
	saveTerraformOutputFailure = "could not save Terraform output to %s: %v"
	destroyStep                = "destroy"
	liveKeepDetail             = "LIVE_KEEP=1"
)

type live struct {
	o                *output
	bin              execpath.TerraformCLI
	dir, runDir, rc  string
	vars             map[string]string
	pace             time.Duration
	cluster, workers string
	results          string
	outOfState       string
	originalUID      string
}

func requireNoState(dir string) error {
	var existing []string
	for _, name := range []string{terraformStateFile, terraformStateBackupFile} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			existing = append(existing, path)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if len(existing) > 0 {
		return fail("refusing to start over existing Terraform state at %s. Destroy or recover the earlier run first", strings.Join(existing, " and "))
	}
	return nil
}

func newLive(ctx context.Context, o *output, repo string, bin execpath.TerraformCLI) (*live, error) {
	return newLiveIn(ctx, o, repo, bin, filepath.Join(repo, "examples", "live"), filepath.Join(repo, ".live"))
}

func newLiveIn(ctx context.Context, o *output, repo string, bin execpath.TerraformCLI, dir, runDir string) (*live, error) {
	l := &live{o: o, bin: bin, dir: dir, runDir: runDir, vars: map[string]string{}}
	l.results = filepath.Join(l.runDir, "results.txt")
	var err error
	if l.pace, err = seconds("LIVE_MINT_PACE", 6); err != nil {
		return nil, err
	}
	for _, f := range []string{".terraform", ".terraform.lock.hcl"} {
		if err = os.RemoveAll(filepath.Join(l.dir, f)); err != nil {
			return nil, err
		}
	}
	if err = privateDir(l.runDir); err != nil {
		return nil, err
	}
	o.warn("the yellow \"Provider development overrides are in effect\" line below is the")
	o.warn("override working, not a failure. Do not run `%s init`.", filepath.Base(bin.Path()))
	if l.rc, err = buildProvider(ctx, o, repo, l.runDir, "0.0.0-live"); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *live) out() io.Writer { return l.o.out }

func (l *live) tf(ctx context.Context, w io.Writer, action tfAction) int {
	return l.tfStreams(ctx, w, w, action)
}

func (l *live) tfStreams(ctx context.Context, stdout, stderr io.Writer, action tfAction) int {
	if action.operation != tfOutput && sleep(ctx, l.pace) != nil {
		return 1
	}
	set := map[string]string{"TF_CLI_CONFIG_FILE": l.rc, "TF_IN_AUTOMATION": "1"}
	var unset []string
	for k, v := range l.vars {
		if v == "" {
			unset = append(unset, "TF_VAR_"+k)
		} else {
			set["TF_VAR_"+k] = v
		}
	}
	args, err := action.args(true)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if err := l.bin.Check(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	// #nosec G204 -- The live harness pins the selected Terraform executable and checks the file is unchanged. tfAction validates output names, resource addresses, IDs and variable values for fixed operations.
	cmd := exec.Command(l.bin.Path(), args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = l.dir, env(set, unset...), stdout, stderr
	return exitCode(cmd.Run())
}

func (l *live) clusterTF(ctx context.Context, w io.Writer, workers string, action tfAction) int {
	action.vars = tfVariables{clusterName: l.cluster, workers: workers}
	return l.tf(ctx, w, action)
}

func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (l *live) destroyCommand(args ...string) string {
	words := []string{"TF_CLI_CONFIG_FILE=" + shellWord(l.rc), shellWord(l.bin.Path()), destroyStep}
	for _, arg := range args {
		words = append(words, shellWord(arg))
	}
	return strings.Join(words, " ")
}

// A platform refusal for an existing pool can leave scaling untested.
// A reservation mentioned elsewhere in a failed apply cannot justify a skip.
func scaleNeedsReservation(workers int, log string) bool {
	if workers <= 0 {
		return false
	}
	text := strings.Join(strings.Fields(strings.ReplaceAll(log, "│", " ")), " ")
	if strings.Count(text, "Error:") != 1 || strings.Contains(text, "Part of the update was sent") {
		return false
	}
	// Keep the guards above global, but take the status and reason only
	// from the scale diagnostic. Plain output has no closing box.
	var lines []string
	inScale := false
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "│"))
		if !inScale {
			inScale = line == "Error: Could not scale the cluster"
			continue
		}
		if strings.HasPrefix(line, "Warning:") || strings.HasPrefix(line, "╵") || strings.HasPrefix(line, "╷") {
			break
		}
		lines = append(lines, strings.Fields(line)...)
	}
	detail := strings.Join(lines, " ")
	if !strings.Contains(detail, "The platform answered 422 ") {
		return false
	}
	message := fmt.Sprintf("has no reservation and %d existing node(s); scale-up without a reservation is only supported when the pool has zero nodes", workers)
	return strings.Contains(detail, message)
}

func liveCreateWorkers(configured, apiVersion string) string {
	workers := cmp.Or(configured, "0")
	n, err := strconv.Atoi(workers)
	if err == nil && n == 0 && provider.EmptyPoolScaleAffected(apiVersion) {
		return "1"
	}
	return configured
}

func (l *live) toFile(ctx context.Context, name, workers string, action tfAction) (int, string) {
	path, f, err := l.openCommandLog(name)
	if err != nil {
		l.o.warn(saveTerraformOutputFailure, path, err)
		return 1, path
	}
	defer func() { _ = f.Close() }()
	return l.clusterTF(ctx, f, workers, action), path
}

func (l *live) openCommandLog(name string) (string, *os.File, error) {
	path := filepath.Join(l.runDir, name)
	f, err := openRunFile(l.runDir, name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	return path, f, err
}

func appendRunRecord(path, status, step, detail string) {
	appendLine(path, strings.TrimRight(fmt.Sprintf("%-5s %-22s %s", status, step, detail), " "))
}

func (l *live) record(status, step, detail string) {
	if privateDir(l.runDir) == nil {
		appendRunRecord(l.results, status, step, detail)
	}
}

func (l *live) output(ctx context.Context, name string) (string, error) {
	return l.outputCommand(ctx, name, tfJSON)
}

func (l *live) outputCommand(ctx context.Context, name string, format tfOutputFormat) (string, error) {
	path, f, err := l.openCommandLog("output-" + name + ".txt")
	if err != nil {
		return "", fail(saveTerraformOutputFailure, path, err)
	}
	defer func() { _ = f.Close() }()
	var stdout bytes.Buffer
	if code := l.tfStreams(ctx, &stdout, f, tfAction{operation: tfOutput, format: format, name: name}); code != 0 {
		return "", fail("terraform output %s failed with exit %d. Full output: %s", name, code, path)
	}
	return stdout.String(), nil
}

var errLiveClusterAbsent = errors.New("no k0rdent_kubernetes_cluster.live instance in Terraform state")

func liveClusterUID(raw []byte) (string, error) {
	var state struct {
		Resources []struct {
			Mode, Type, Name string
			Instances        []struct {
				Attributes struct {
					UID string `json:"uid"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return "", fail("could not decode Terraform state: %v", err)
	}
	var uid string
	var hasInstance bool
	for _, resource := range state.Resources {
		if resource.Mode != "managed" || resource.Type != provider.ResourceName("kubernetes_cluster") || resource.Name != "live" {
			continue
		}
		for _, instance := range resource.Instances {
			if hasInstance {
				return "", fail("Terraform state has more than one k0rdent_kubernetes_cluster.live instance")
			}
			hasInstance = true
			uid = instance.Attributes.UID
		}
	}
	if !hasInstance {
		return "", errLiveClusterAbsent
	}
	if uid == "" {
		return "", fail("Terraform state has no UID for k0rdent_kubernetes_cluster.live")
	}
	return uid, nil
}

func (l *live) saveClusterState() error {
	raw, err := os.ReadFile(filepath.Join(l.dir, terraformStateFile))
	if err != nil {
		return err
	}
	uid, err := liveClusterUID(raw)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(l.runDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.WriteFile("pre-import.tfstate", raw, 0o600); err != nil {
		return err
	}
	l.originalUID = uid
	return nil
}

func (l *live) verifyClusterState() error {
	raw, err := os.ReadFile(filepath.Join(l.dir, terraformStateFile))
	if err != nil {
		return err
	}
	uid, err := liveClusterUID(raw)
	if err != nil {
		return err
	}
	if uid != l.originalUID {
		return fail("k0rdent_kubernetes_cluster.live has UID %s, want the original UID %s", uid, l.originalUID)
	}
	return nil
}

func (l *live) writeKeptVars() error {
	if err := privateDir(l.runDir); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cluster_name = %q\n", l.cluster)
	if l.workers != "" {
		fmt.Fprintf(&b, "worker_nodes = %s\n", l.workers)
	}
	for _, k := range []string{"cluster_type_id", "cluster_type_version", "organization_id", "project_id"} {
		if v := cmp.Or(l.vars[k], os.Getenv("TF_VAR_"+k)); v != "" {
			fmt.Fprintf(&b, "%s = %q\n", k, v)
		}
	}
	return os.WriteFile(filepath.Join(l.runDir, keptVarsFile), []byte(b.String()), 0o600)
}

const (
	keptVarsFile = "kept.tfvars"
	notChosenYet = "not chosen yet"

	varClusterName = "cluster_name="
	varWorkerNodes = "worker_nodes="
)

var (
	replaces  = regexp.MustCompile(`must be replaced|forces replacement|destroy and then create`)
	stepsSaid = regexp.MustCompile(`This plan upgrades the cluster in [0-9]* [a-z]*`)
)

func plansReplacement(path string) bool {
	raw := []byte(readText(path))
	return replaces.Match(raw)
}

func removeState(dir string, others ...string) {
	states := []string{filepath.Join(dir, terraformStateFile), filepath.Join(dir, terraformStateBackupFile)}
	backups, err := filepath.Glob(filepath.Join(dir, "terraform.tfstate.*.backup"))
	if err != nil {
		return
	}
	for _, path := range backups {
		name := filepath.Base(path)
		middle := strings.TrimSuffix(strings.TrimPrefix(name, "terraform.tfstate."), ".backup")
		if middle != "" && strings.IndexFunc(middle, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
			states = append(states, path)
		}
	}
	for _, p := range append(states, others...) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if err := os.RemoveAll(p); err != nil {
			fmt.Fprintln(os.Stderr, "could not remove", p+":", err)
		}
	}
}

func (l *live) failed(step, detail string, f string, a ...any) error {
	l.record("FAIL", step, detail)
	return fail(f, a...)
}

func liveRun(ctx context.Context, o *output, repo string, mode liveMode) (err error) {
	bin, err := terraformBin()
	if err != nil {
		return err
	}
	c, err := readLiveConfig(false)
	if err != nil {
		return err
	}
	switch confirm := os.Getenv("LIVE_CONFIRM"); {
	case confirm == "":
		return fail("make live creates REAL resources on %s.\n\n   Confirm the landscape by naming its host:\n\n       LIVE_CONFIRM=%s make live\n\n   Use 'make live-preflight' first. It is read-only and tells you whether the\n   credential, the region and the catalog are usable", c.endpoint, c.host)
	case confirm != c.host:
		return fail("LIVE_CONFIRM is %q but %s's host is %q.\n\n   They have to match. This guard exists so that a shell still holding a\n   production endpoint cannot run a create because the command was in history", confirm, envVar("ENDPOINT"), c.host)
	}
	keep := os.Getenv("LIVE_KEEP") == "1"
	if err = requireNoState(filepath.Join(repo, "examples", "live")); err != nil {
		return err
	}
	runDir := filepath.Join(repo, ".live")
	if err = privateDir(runDir); err != nil {
		return err
	}
	l := &live{o: o, cluster: cmp.Or(os.Getenv("LIVE_CLUSTER"), fmt.Sprintf("tf-live-%d", time.Now().Unix())), runDir: runDir,
		results: filepath.Join(runDir, "results.txt"), dir: filepath.Join(repo, "examples", "live")}
	if err = os.WriteFile(l.results, fmt.Appendf(nil, "k0rdent AI Terraform provider, live run\ndate:       %s\nendpoint:   %s\nregion:     %s\nproject:    %s\ncredential: %s\ncluster:    %s\n\n",
		now(), c.endpoint, c.region, c.projectSays, c.credKind, l.cluster), 0o600); err != nil {
		return err
	}
	destroyed := false
	defer func() { l.finishRun(ctx, c, keep, &destroyed, &err) }()
	if err = l.lifecycle(ctx, c, bin, keep, &destroyed); err != nil {
		return err
	}
	return mode.report(o, c.host, readText(l.results))
}

func (l *live) finishRun(ctx context.Context, c liveConfig, keep bool, destroyed *bool, err *error) {
	switch {
	case *destroyed:
	case keep:
		if l.identityNeedsRecovery(context.WithoutCancel(ctx)) {
			l.warnIdentityRecovery(c.host)
			l.record("FAIL", destroyStep, "cleanup identity recovery failed; "+l.cluster+" may still exist")
			break
		}
		if l.rc == "" {
			l.o.warn("LIVE_KEEP=1, leaving %s in place. The provider build did not complete, so no destroy command is available.", l.cluster)
			l.record("SKIP", destroyStep, liveKeepDetail)
			break
		}
		if l.writeKeptVars() == nil {
			l.o.warn("LIVE_KEEP=1, leaving %s in place. Destroy it with:", l.cluster)
			l.o.warn("  cd %s && %s", shellWord(l.dir), l.destroyCommand("-var-file="+filepath.Join(l.runDir, keptVarsFile)))
		} else {
			l.o.warn("LIVE_KEEP=1, leaving %s in place, but %s could not be written.", l.cluster, filepath.Join(l.runDir, keptVarsFile))
			l.o.warn("destroy it with: cd %s && %s", shellWord(l.dir), l.destroyCommand("-var", varClusterName+l.cluster))
		}
		l.record("SKIP", destroyStep, liveKeepDetail)
	case l.rc != "":
		*destroyed = l.cleanup(context.WithoutCancel(ctx), c.host)
	}
	if *destroyed && !keep {
		removeState(l.dir, ".terraform", ".terraform.lock.hcl")
	}
	l.o.say("\n%sResults: %s%s", l.o.dim, l.results, l.o.rset)
	if *err == nil {
		*err = stoppedBy(ctx)
	}
}

func (l *live) identityNeedsRecovery(_ context.Context) bool {
	if l.outOfState != "" {
		return true
	}
	return l.originalUID != "" && l.verifyClusterState() != nil
}

func (l *live) warnIdentityRecovery(host string) {
	l.o.warn("cleanup is INCOMPLETE because the original cluster could not be restored to state. %s"+mayStillExist+" on %s.", l.cluster, host)
	l.o.warn("the pre-import state is %s", filepath.Join(l.runDir, "pre-import.tfstate"))
	id := l.outOfState
	if id == "" {
		id = l.cluster
	}
	l.o.warn("recover identity before any destroy; the scoped import ID is %s", id)
	if l.outOfState != "" {
		if err := l.writeKeptVars(); err != nil {
			l.o.warn("could not write %s: %v", filepath.Join(l.runDir, keptVarsFile), err)
		} else {
			l.o.warn("restore the missing address with the saved import id: cd %s && TF_CLI_CONFIG_FILE=%s %s import -var-file=%s %s %s",
				shellArg(l.dir), shellArg(l.rc), shellArg(l.bin.Path()), shellArg(filepath.Join(l.runDir, keptVarsFile)),
				shellArg(provider.ResourceName("kubernetes_cluster")+".live"), shellArg(l.outOfState))
		}
		l.o.warn("confirm the import succeeded, then destroy with that provider configuration and those variables")
	}
}

func (l *live) cleanup(ctx context.Context, host string) bool {
	o := l.o
	o.step("Cleaning up")
	o.note("recovering state before attempting a destroy")
	identityFailed := false
	if l.outOfState != "" {
		if l.clusterTF(ctx, io.Discard, cmpOr(l.workers, "0"), tfAction{operation: tfImport, addresses: []string{provider.ResourceName("kubernetes_cluster") + ".live"}, id: l.outOfState}) != 0 {
			identityFailed = true
			o.warn("could not import %s back into state for the destroy", l.outOfState)
		} else if err := l.verifyClusterState(); err != nil {
			identityFailed = true
			o.warn("could not verify the re-imported cluster identity: %v", err)
		}
	} else if l.originalUID != "" {
		// A partial destroy can already have removed the cluster from state.
		if err := l.verifyClusterState(); err != nil && !errors.Is(err, errLiveClusterAbsent) {
			identityFailed = true
			o.warn("could not verify the cluster identity before cleanup: %v", err)
		}
	}
	if identityFailed {
		l.warnIdentityRecovery(host)
		detail := "cleanup identity recovery failed; " + l.cluster + mayStillExist
		if l.outOfState != "" {
			detail = "cleanup re-import failed for " + l.outOfState + "; " + l.cluster + mayStillExist
		}
		l.record("FAIL", destroyStep, detail)
		return false
	}
	code, log := l.cleanupDestroy(ctx, tfAction{operation: tfDestroy, vars: tfVariables{clusterName: l.cluster, workers: l.workers}})
	if code == 0 {
		o.good("destroyed %s", l.cluster)
		l.record("PASS", destroyStep, "on cleanup")
		return true
	}
	o.warn("the cleanup destroy FAILED. %s"+mayStillExist+" on %s.", l.cluster, host)
	if log != "" {
		o.warn("Full output: %s", log)
	}
	o.warn("check it by hand: cd %s && %s", shellWord(l.dir), l.destroyCommand("-var", varClusterName+l.cluster))
	l.record("FAIL", destroyStep, "cleanup destroy failed; "+l.cluster+mayStillExist)
	return false
}

func shellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func (l *live) cleanupDestroy(ctx context.Context, action tfAction) (int, string) {
	path, f, err := l.openCommandLog("cleanup-destroy.txt")
	if err != nil {
		l.o.warn(saveTerraformOutputFailure, path, err)
		return l.tf(ctx, io.Discard, action), ""
	}
	defer func() { _ = f.Close() }()
	return l.tf(ctx, f, action), path
}

func (l *live) lifecycle(ctx context.Context, c liveConfig, bin execpath.TerraformCLI, keep bool, destroyed *bool) error {
	o := l.o
	o.say("%s", o.bold("k0rdent AI Terraform provider, LIVE run"))
	o.note("runner: %s,  %s", cliVersion(bin), runtime.Version())
	o.warn("this creates real resources on %s and destroys them again", c.host)
	o.note("cluster id: %s", l.cluster)

	o.step("1/8  Build the provider")
	_ = os.Remove(filepath.Join(l.runDir, keptVarsFile))
	built, err := newLive(ctx, o, filepath.Dir(filepath.Dir(l.dir)), bin)
	if err != nil {
		return err
	}
	l.bin, l.rc, l.pace, l.vars = built.bin, built.rc, built.pace, map[string]string{}
	for _, k := range []string{"cluster_type_id", "cluster_type_version"} {
		l.vars[k] = os.Getenv("TF_VAR_" + k)
	}
	l.record("PASS", "build", "")

	// The unversioned reference binds the latest, leaving nothing to upgrade to, so pin the oldest.
	up, skip, err := l.pickUpgrade(ctx, c)
	if err != nil {
		return l.failed("upgrade", "could not read the cluster type's versions", "could not read the cluster type's versions to plan the upgrade step: %v", err)
	}

	o.step("2/8  terraform apply, create the cluster")
	createWorkers := liveCreateWorkers(os.Getenv("LIVE_WORKERS"), os.Getenv("K0RDENT_API_VERSION"))
	if l.clusterTF(ctx, o.out, createWorkers, tfAction{operation: tfApply}) != 0 {
		return l.failed("apply", "terraform apply failed", "terraform apply failed")
	}
	workers, err := l.outputCommand(ctx, "worker_nodes", tfRaw)
	if err != nil {
		return l.failed("apply", "no worker_nodes output", "%v", err)
	}
	l.workers = strings.TrimSpace(workers)
	o.good("applied")
	l.record("PASS", "apply", fmt.Sprintf("cluster %s, %s worker(s)", l.cluster, l.workers))

	o.step("3/8  terraform plan, THE MEASUREMENT")
	o.say("%s   Everything else is setup. This is the claim: a plan straight after an\n   apply, with the configuration untouched, must report no changes. Exit 0\n   means no changes, 2 means changes, 1 means error.%s", o.dim, o.rset)
	switch code := l.clusterTF(ctx, o.out, l.workers, tfAction{operation: tfPlan, detailed: true}); code {
	case 0:
		o.good("exit 0, no changes. The round trip held against a real server.")
		l.record("PASS", "replan", "exit 0, no changes")
	case 2:
		return l.failed("replan", "exit 2, plan proposes changes after a no-op apply", "exit 2: the plan proposes changes after an apply that changed nothing.\n   That is a real finding. Read the diff above: if the provider is wrong, fix the\n   provider; if the contract is wrong, file it as a spec finding")
	default:
		return l.failed("replan", fmt.Sprintf("terraform plan exit %d", code), "terraform plan failed with exit %d", code)
	}

	o.step("4/8  The round trip, made visible")
	l.tf(ctx, o.out, tfAction{operation: tfOutput, name: "cluster_type_round_trip"})
	o.note("if those two strings differ and the plan above was still clean, the provider")
	o.note("is tolerating the platform's version resolution rather than proposing to")
	o.note("change an immutable field forever. That is the single most valuable result.")

	if err := l.scaleAndReplan(ctx); err != nil {
		return err
	}

	o.step("6/8  Upgrade in place, then plan again")
	if skip != "" {
		o.warn("SKIPPED: %s", skip)
		l.record("SKIP", "upgrade", skip)
	} else if upgradeErr := l.upgrade(ctx, up); upgradeErr != nil {
		return upgradeErr
	}

	if err := l.importAndReplan(ctx, c.region); err != nil {
		return err
	}

	return l.destroyOrKeep(ctx, c.host, keep, destroyed)
}

func (l *live) scaleAndReplan(ctx context.Context) error {
	o := l.o
	o.step("5/8  Scale the cluster, then plan again")
	n, err := strconv.Atoi(l.workers)
	if err != nil {
		return l.failed("apply", "worker_nodes is "+l.workers, "the apply's worker_nodes output is %q, not a number", l.workers)
	}
	scaled := strconv.Itoa(n + 1)
	o.note("worker pool %s to %s nodes", l.workers, scaled)
	code, scaleLog := l.toFile(ctx, "scale.txt", scaled, tfAction{operation: tfApply})
	switch {
	case code == 0:
		if replan := l.clusterTF(ctx, io.Discard, scaled, tfAction{operation: tfPlan, detailed: true}); replan != 0 {
			return l.failed("scale", fmt.Sprintf("re-plan after scale exit %d", replan), "the plan after scaling proposes changes (exit %d)", replan)
		}
		o.good("scaled, and the plan is still clean")
		l.record("PASS", "scale", fmt.Sprintf("%s to %s, re-plan exit 0", l.workers, scaled))
		l.workers = scaled
	case scaleNeedsReservation(n, readText(scaleLog)):
		o.warn("SKIPPED: the platform requires a node reservation to resize this pool. Full output: %s", scaleLog)
		o.note("The platform reported no reservation for the existing nodes. This run did not verify scaling.")
		l.record("SKIP", "scale", "platform requires a node reservation")
	default:
		for _, e := range firstErrors(scaleLog, 3) {
			o.say("     %s", e)
		}
		return l.failed("scale", "scale apply failed, see "+scaleLog, "the scale apply failed. Full output: %s", scaleLog)
	}

	return nil
}

func (l *live) importAndReplan(ctx context.Context, region string) error {
	o := l.o
	o.step("7/8  Import, drop the cluster from state and adopt it back")
	projectOutput, err := l.output(ctx, "project")
	if err != nil {
		return l.failed("import", "no project output", "%v", err)
	}
	var project struct{ ID string }
	if err := json.Unmarshal([]byte(projectOutput), &project); err != nil {
		return l.failed("import", "no project output", "could not read the project output: %v", err)
	}
	id := l.cluster
	if project.ID != "" {
		id = region + "/" + project.ID + "/" + l.cluster
	}
	if err := l.saveClusterState(); err != nil {
		return l.failed("import", "could not preserve the pre-import state", "could not preserve the pre-import state: %v", err)
	}
	if l.tf(ctx, io.Discard, tfAction{operation: tfStateRM, addresses: []string{provider.ResourceName("kubernetes_cluster") + ".live"}}) != 0 {
		return l.failed("import", "state rm failed", "could not remove the cluster from state")
	}
	l.outOfState = id
	o.note("removed from state; the cluster still exists on the platform")
	if l.clusterTF(ctx, io.Discard, l.workers, tfAction{operation: tfImport, addresses: []string{provider.ResourceName("kubernetes_cluster") + ".live"}, id: id}) != 0 {
		return l.failed("import", "terraform import failed", "terraform import failed")
	}
	if err := l.verifyClusterState(); err != nil {
		return l.failed("import", "import returned a different cluster UID", "import of %s did not restore the original cluster: %v", id, err)
	}
	l.outOfState = ""
	o.good("imported the original cluster, state rebuilt from the platform alone")
	switch code, plan := l.toFile(ctx, "import-plan.txt", l.workers, tfAction{operation: tfPlan, detailed: true}); code {
	case 0:
		o.good("the plan after import is already clean")
		l.record("PASS", "import", "re-plan exit 0")
	case 2:
		if plansReplacement(plan) {
			return l.failed("import", "plan after import proposes a REPLACEMENT", "the plan after import proposes REPLACING a running resource.\n   Nothing changed but the state's provenance, so this is a provider bug. Full output: %s", plan)
		}
		o.note("the plan proposes an in-place update, which is expected: cluster_type moves from")
		o.note("the platform's resolved reference to the head form the configuration uses. It is an")
		o.note("in-place update, NOT a replacement. Getting that wrong destroys a running cluster. Full output: %s", plan)
		if applyExit, log := l.toFile(ctx, "import-reconcile.txt", l.workers, tfAction{operation: tfApply}); applyExit != 0 {
			return l.failed("import", "reconciling apply failed", "the reconciling apply failed. Full output: %s", log)
		}
		switch replanExit, log := l.toFile(ctx, "import-reconciled-plan.txt", l.workers, tfAction{operation: tfPlan, detailed: true}); replanExit {
		case 0:
		case 2:
			return l.failed("import", "plan after reconciling exit 2", "the plan after reconciling still proposes changes. Full output: %s", log)
		default:
			return l.failed("import", fmt.Sprintf("plan after reconciling exit %d", replanExit), "the plan after reconciling failed (exit %d). Full output: %s", replanExit, log)
		}
		o.good("reconciled, and the plan is clean")
		l.record("PASS", "import", "in-place reconcile, then exit 0")
	default:
		return l.failed("import", fmt.Sprintf("plan after import exit %d", code), "the plan after import failed with exit %d", code)
	}

	return nil
}

func (l *live) destroyOrKeep(ctx context.Context, host string, keep bool, destroyed *bool) error {
	o := l.o
	o.step("8/8  terraform destroy")
	if keep {
		if l.writeKeptVars() == nil {
			o.warn("LIVE_KEEP=1, not destroying %s. Its variables are in %s", l.cluster, filepath.Join(l.runDir, keptVarsFile))
		} else {
			o.warn("LIVE_KEEP=1, not destroying %s, but %s could not be written", l.cluster, filepath.Join(l.runDir, keptVarsFile))
		}
		l.record("SKIP", destroyStep, liveKeepDetail)
		*destroyed = true
	} else {
		if l.originalUID != "" {
			if err := l.verifyClusterState(); err != nil {
				return l.failed(destroyStep, "cluster identity changed", "refusing to destroy an unverified cluster: %v", err)
			}
		}
		if l.clusterTF(ctx, o.out, l.workers, tfAction{operation: tfDestroy}) != 0 {
			return l.failed(destroyStep, "terraform destroy failed", "terraform destroy failed. %s"+mayStillExist+" on %s", l.cluster, host)
		}
		o.good("destroyed")
		l.record("PASS", destroyStep, "")
		*destroyed = true
	}

	return nil
}

type clusterTypeVersion struct {
	VersionID string          `json:"versionId"`
	Version   json.RawMessage `json:"version"`
	Status    string          `json:"status"`
}

func (v clusterTypeVersion) text() string { return strings.Trim(string(v.Version), `"`) }

func (v clusterTypeVersion) number() float64 {
	f, err := strconv.ParseFloat(v.text(), 64)
	if err != nil {
		return 0
	}
	return f
}

type upgradePick struct{ from, fromN, to, toN string }

func (l *live) pickUpgrade(ctx context.Context, c liveConfig) (upgradePick, string, error) {
	var up upgradePick
	switch v := os.Getenv("LIVE_UPGRADE"); {
	case v == "0":
		l.o.note("no upgrade this run: LIVE_UPGRADE=0")
		return up, "LIVE_UPGRADE=0", nil
	case v == "" && !onThisMachine(c.host):
		why := "off by default away from a local stack, set LIVE_UPGRADE=1"
		l.o.note("no upgrade this run: %s", why)
		return up, why, nil
	}
	api, err := client(c.endpoint, c.cred)
	if err != nil {
		return up, "", err
	}
	region := c.region
	ct := l.vars["cluster_type_id"]
	if ct == "" {
		types, lerr := listAll(ctx, "clusterTypes", func(ctx context.Context, n int) (*http.Response, error) {
			off, lim, pageErr := pageOf(n)
			if pageErr != nil {
				return nil, pageErr
			}
			return api.ListClusterTypes(ctx, region, &k0rdent.ListClusterTypesParams{Offset: off, Limit: lim})
		})
		if lerr != nil {
			return up, "", lerr
		}
		if len(types) == 0 {
			l.o.note("no upgrade this run: the catalog is empty")
			return up, "the catalog is empty", nil
		}
		ids := make([]string, 0, len(types))
		for _, t := range types {
			ids = append(ids, field(t, "id"))
		}
		ct = slices.Min(ids)
	}
	status := k0rdent.ClusterTypeVersionStatus("available")
	body, err := get(ctx, func(ctx context.Context) (*http.Response, error) {
		return api.ListClusterTypeVersions(ctx, region, ct, &k0rdent.ListClusterTypeVersionsParams{Status: &status})
	})
	if err != nil {
		return up, "", err
	}
	var list struct{ Versions []clusterTypeVersion }
	if err := json.Unmarshal(body, &list); err != nil {
		return up, "", err
	}
	vs := slices.DeleteFunc(list.Versions, func(v clusterTypeVersion) bool { return v.Status != "available" })
	slices.SortStableFunc(vs, func(a, b clusterTypeVersion) int { return cmp.Compare(a.number(), b.number()) })
	if len(vs) < 2 {
		why := ct + " has fewer than two available versions"
		l.o.note("no upgrade this run: %s", why)
		return up, why, nil
	}
	first, last := vs[0], vs[len(vs)-1]
	up = upgradePick{first.VersionID, first.text(), last.VersionID, last.text()}
	l.vars["cluster_type_id"], l.vars["cluster_type_version"] = ct, up.from
	l.o.note("creating on %s version %s, to upgrade to version %s later", ct, up.fromN, up.toN)
	return up, "", nil
}

func (l *live) upgrade(ctx context.Context, up upgradePick) error {
	o := l.o
	l.vars["cluster_type_version"] = up.to
	o.note("version %s to %s", up.fromN, up.toN)
	code, plan := l.toFile(ctx, "upgrade-plan.txt", l.workers, tfAction{operation: tfPlan})
	switch {
	case code != 0:
		return l.failed("upgrade", "the upgrade plan failed, see "+plan, "the upgrade plan failed. Full output: %s", plan)
	case plansReplacement(plan):
		return l.failed("upgrade", "the upgrade plan proposes a REPLACEMENT", "the upgrade plan proposes REPLACING the cluster. Full output: %s", plan)
	}
	raw := []byte(readText(plan))
	said := stepsSaid.FindString(string(raw))
	if said != "" {
		o.note("%s", said)
	}
	if applied, log := l.toFile(ctx, "upgrade.txt", l.workers, tfAction{operation: tfApply}); applied != 0 {
		return l.failed("upgrade", "the upgrade apply failed, see "+log, "the upgrade apply failed. Full output: %s", log)
	}
	tripOutput, err := l.output(ctx, "cluster_type_round_trip")
	if err != nil {
		return l.failed("upgrade", "no cluster_type_round_trip output", "%v", err)
	}
	var trip struct{ Returned string }
	if err := json.Unmarshal([]byte(tripOutput), &trip); err != nil {
		return l.failed("upgrade", "no cluster_type_round_trip output", "could not read the cluster_type_round_trip output: %v", err)
	}
	if !strings.HasSuffix(trip.Returned, "/versions/"+up.to) {
		return l.failed("upgrade", fmt.Sprintf("after the apply the platform reports %s, not version %s", trip.Returned, up.toN),
			"the upgrade applied but the platform reports %s, not .../versions/%s", trip.Returned, up.to)
	}
	o.good("the platform now reports %s", trip.Returned)
	if replan := l.clusterTF(ctx, io.Discard, l.workers, tfAction{operation: tfPlan, detailed: true}); replan != 0 {
		return l.failed("upgrade", fmt.Sprintf("re-plan after upgrade exit %d", replan), "the plan after upgrading proposes changes (exit %d)", replan)
	}
	o.good("upgraded, and the plan is still clean")
	detail := fmt.Sprintf("version %s to %s", up.fromN, up.toN)
	if s := strings.TrimPrefix(said, "This plan upgrades the cluster in "); said != "" {
		detail += ", " + s
	}
	l.record("PASS", "upgrade", detail+", re-plan exit 0")

	const headRef = "head-ref"
	l.vars["cluster_type_version"] = ""
	code, plan = l.toFile(ctx, "head-plan.txt", l.workers, tfAction{operation: tfPlan})
	switch {
	case code != 0:
		return l.failed(headRef, "plan with the unversioned reference failed, see "+plan, "the plan with the unversioned reference failed. Full output: %s", plan)
	case plansReplacement(plan):
		return l.failed(headRef, "the unversioned reference plans a REPLACEMENT", "moving to the unversioned reference plans REPLACING the cluster. Full output: %s", plan)
	}
	if l.clusterTF(ctx, io.Discard, l.workers, tfAction{operation: tfApply}) != 0 {
		return l.failed(headRef, "apply with the unversioned reference failed", "the apply with the unversioned reference failed")
	}
	if replan := l.clusterTF(ctx, io.Discard, l.workers, tfAction{operation: tfPlan, detailed: true}); replan != 0 {
		return l.failed(headRef, fmt.Sprintf("re-plan with the unversioned reference exit %d", replan), "the unversioned reference does not plan clean after its apply (exit %d)", replan)
	}
	l.tf(ctx, o.out, tfAction{operation: tfOutput, name: "cluster_type_round_trip"})
	o.good("the unversioned reference holds against the platform's pinned answer")
	l.record("PASS", headRef, "in-place to the unversioned reference, re-plan exit 0")
	l.vars["cluster_type_version"] = up.to
	return nil
}
