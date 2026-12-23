package realapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
)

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

// A server may answer fewer rows than asked for, so read until a page is empty.
func listAll(ctx context.Context, key string, call func(context.Context, int) (*http.Response, error)) ([]map[string]any, error) {
	var all []map[string]any
	for range 50 {
		body, err := get(ctx, func(ctx context.Context) (*http.Response, error) { return call(ctx, len(all)) })
		if err != nil {
			return all, err
		}
		page, err := rows(body, key)
		if err != nil && emptyOptionalList(body, key) {
			return all, nil
		}
		if err != nil || len(page) == 0 {
			return all, err
		}
		all = append(all, page...)
	}
	return all, nil
}

func rows(body []byte, key string) ([]map[string]any, error) {
	var page map[string]json.RawMessage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	return decodeList[map[string]any](page, key)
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

func pageOf(offset int) (*k0rdent.Offset, *k0rdent.Limit) {
	o, l := k0rdent.Offset(offset), k0rdent.Limit(100)
	return &o, &l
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

	o.step("1/5  Mint an access token")
	anon, err := k0rdent.New(c.endpoint, k0rdent.WithTimeout(tokenTimeout))
	if err != nil {
		return err
	}
	grant, err := c.cred.Grant()
	if err == nil {
		_, err = get(ctx, func(ctx context.Context) (*http.Response, error) { return anon.MintToken(ctx, grant) })
	}
	if err != nil {
		return fail("the credential could not mint a token: %v\n\n   A 401 means a wrong client id, secret or API key. Prefer a service account.\n   A 429 means token requests are rate limited; wait a minute", err)
	}
	o.good("minted an access token")
	api, err := client(c.endpoint, c.cred)
	if err != nil {
		return err
	}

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

	o.step("3/5  The organizations and projects this credential can see")
	if orgs, lerr := listAll(ctx, "organizations", func(ctx context.Context, n int) (*http.Response, error) {
		off, lim := pageOf(n)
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
		off, lim := pageOf(n)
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
	if c.region == "" {
		o.say("\n%s. The credential works. Pick a region whose type is\n\"regional\" from the list above and run it again:\n\n   %s\n   %s\n", o.bold("PREFLIGHT PASS so far"),
			o.bold("export "+envVar("REGION")+"=<a regional id>"), o.bold("make live-preflight"))
		return nil
	}

	o.step("4/5  The cluster-type catalog for " + c.region)
	cts, err := listAll(ctx, "clusterTypes", func(ctx context.Context, n int) (*http.Response, error) {
		off, lim := pageOf(n)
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

	o.step("5/5  terraform plan, the provider's own read path")
	o.note("a plan reads the data sources and proposes a create. It applies nothing.")
	l, err := newLive(ctx, o, repo, bin)
	if err != nil {
		return err
	}
	switch code := l.tf(ctx, l.out(), "plan", flagDetailedExitcode, "-var", varClusterName+cmp.Or(os.Getenv("LIVE_CLUSTER"), "tf-live-preflight")); code {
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

type live struct {
	o                    *output
	bin, dir, runDir, rc string
	vars                 map[string]string
	pace                 time.Duration
	cluster, workers     string
	results              string
	outOfState           string
}

func newLive(ctx context.Context, o *output, repo, bin string) (*live, error) {
	l := &live{o: o, bin: bin, dir: filepath.Join(repo, "examples", "live"), runDir: filepath.Join(repo, ".live"), vars: map[string]string{}}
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
	o.warn("override working, not a failure. Do not run `%s init`.", filepath.Base(bin))
	if l.rc, err = buildProvider(ctx, o, repo, l.runDir, "0.0.0-live"); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *live) out() io.Writer { return l.o.out }

func (l *live) tf(ctx context.Context, w io.Writer, args ...string) int {
	if args[0] != "output" && sleep(ctx, l.pace) != nil {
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
	cmd := exec.Command(l.bin, withFlags(args)...) //nolint:gosec // the CLI under test
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = l.dir, env(set, unset...), w, w
	return exitCode(cmd.Run())
}

func (l *live) clusterTF(ctx context.Context, w io.Writer, workers string, args ...string) int {
	return l.tf(ctx, w, append([]string{args[0], "-var", varClusterName + l.cluster, "-var", varWorkerNodes + workers}, args[1:]...)...)
}

// Terraform reads flags only before its arguments, such as an import address and id.
func withFlags(args []string) []string {
	n, flags := 1, []string{flagNoInput, flagNoColor}
	switch args[0] {
	case "state":
		n, flags = 2, []string{flagNoColor}
	case "output":
		flags = []string{flagNoColor}
	}
	n = min(n, len(args))
	return append(append(append([]string{}, args[:n]...), flags...), args[n:]...)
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

func (l *live) toFile(ctx context.Context, name, workers string, args ...string) (int, string) {
	path, f, err := l.openCommandLog(name)
	if err != nil {
		l.o.warn("could not save Terraform output to %s: %v", path, err)
		return 1, path
	}
	defer func() { _ = f.Close() }()
	return l.clusterTF(ctx, f, workers, args...), path
}

func (l *live) openCommandLog(name string) (string, *os.File, error) {
	path := filepath.Join(l.runDir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // under the run's own directory
	return path, f, err
}

func (l *live) record(status, step, detail string) {
	if privateDir(l.runDir) == nil {
		appendLine(l.results, strings.TrimRight(fmt.Sprintf("%-5s %-22s %s", status, step, detail), " "))
	}
}

func (l *live) output(ctx context.Context, name string) string {
	var b bytes.Buffer
	l.tf(ctx, &b, "output", "-json", name)
	return b.String()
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
	states, err := filepath.Glob(filepath.Join(dir, "terraform.tfstate*"))
	if err != nil {
		return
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

func liveRun(ctx context.Context, o *output, repo string) (err error) {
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
	defer func() {
		switch {
		case destroyed:
		case keep:
			if l.writeKeptVars() == nil {
				o.warn("LIVE_KEEP=1, leaving %s in place. Destroy it with:", l.cluster)
				o.warn("  cd %s && %s destroy -var-file=%s", l.dir, filepath.Base(bin), filepath.Join(runDir, keptVarsFile))
			} else {
				o.warn("LIVE_KEEP=1, leaving %s in place, but %s could not be written.", l.cluster, filepath.Join(runDir, keptVarsFile))
				o.warn("destroy it with: cd %s && %s destroy -var cluster_name=%s", l.dir, filepath.Base(bin), l.cluster)
			}
			l.record("SKIP", "destroy", "LIVE_KEEP=1")
		case l.rc != "":
			destroyed = l.cleanup(context.WithoutCancel(ctx), c.host)
		}
		if destroyed && !keep {
			removeState(l.dir, ".terraform", ".terraform.lock.hcl")
		}
		o.say("\n%sResults: %s%s", o.dim, l.results, o.rset)
		if err == nil {
			err = stoppedBy(ctx)
		}
	}()
	return l.lifecycle(ctx, c, bin, keep, &destroyed)
}

func (l *live) cleanup(ctx context.Context, host string) bool {
	o := l.o
	o.step("Cleaning up")
	o.note("recovering state before attempting a destroy")
	// The cluster must be back in state before a destroy can find it.
	recoveryFailed := false
	if l.outOfState != "" && l.clusterTF(ctx, io.Discard, cmpOr(l.workers, "0"), "import",
		provider.ResourceName("kubernetes_cluster")+".live", l.outOfState) != 0 {
		recoveryFailed = true
		o.warn("could not import %s back into state for the destroy", l.cluster)
	}
	if recoveryFailed {
		o.warn("the recovery import FAILED, so no destroy was attempted. %s may still exist on %s.", l.cluster, host)
		if err := l.writeKeptVars(); err != nil {
			o.warn("could not write %s: %v", filepath.Join(l.runDir, keptVarsFile), err)
		} else {
			o.warn("restore the missing address with the saved import id: cd %s && TF_CLI_CONFIG_FILE=%s %s import -var-file=%s %s %s",
				shellArg(l.dir), shellArg(l.rc), shellArg(l.bin), shellArg(filepath.Join(l.runDir, keptVarsFile)),
				shellArg(provider.ResourceName("kubernetes_cluster")+".live"), shellArg(l.outOfState))
		}
		o.warn("confirm the import succeeded, then destroy with that provider configuration and those variables")
		l.record("FAIL", "destroy", "recovery import failed; "+l.cluster+" may still exist")
		return false
	}
	args := []string{"destroy", flagAutoApprove, "-var", varClusterName + l.cluster}
	if l.workers != "" {
		args = append(args, "-var", varWorkerNodes+l.workers)
	}
	code, log := l.cleanupDestroy(ctx, args)
	if code == 0 {
		o.good("destroyed %s", l.cluster)
		l.record("PASS", "destroy", "on cleanup")
		return true
	}
	o.warn("the cleanup destroy FAILED. %s may still exist on %s.", l.cluster, host)
	if log != "" {
		o.warn("Full output: %s", log)
	}
	o.warn("check it by hand: cd %s && %s destroy -var cluster_name=%s", l.dir, filepath.Base(l.bin), l.cluster)
	l.record("FAIL", "destroy", "cleanup destroy failed; "+l.cluster+" may still exist")
	return false
}

func shellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func (l *live) cleanupDestroy(ctx context.Context, args []string) (int, string) {
	path, f, err := l.openCommandLog("cleanup-destroy.txt")
	if err != nil {
		l.o.warn("could not save Terraform output to %s: %v", path, err)
		return l.tf(ctx, io.Discard, args...), ""
	}
	defer func() { _ = f.Close() }()
	return l.tf(ctx, f, args...), path
}

func (l *live) lifecycle(ctx context.Context, c liveConfig, bin string, keep bool, destroyed *bool) error {
	o := l.o
	o.say("%s", o.bold("k0rdent AI Terraform provider, LIVE run"))
	o.note("runner: %s,  %s", cliVersion(bin), runtime.Version())
	o.warn("this creates real resources on %s and destroys them again", c.host)
	o.note("cluster id: %s", l.cluster)

	o.step("1/8  Build the provider")
	for _, f := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		_ = os.Remove(filepath.Join(l.dir, f))
	}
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
	args := []string{"apply", flagAutoApprove, "-var", varClusterName + l.cluster}
	if w := os.Getenv("LIVE_WORKERS"); w != "" {
		args = append(args, "-var", varWorkerNodes+w)
	}
	if l.tf(ctx, o.out, args...) != 0 {
		return l.failed("apply", "terraform apply failed", "terraform apply failed")
	}
	var workers bytes.Buffer
	l.tf(ctx, &workers, "output", "-raw", "worker_nodes")
	l.workers = strings.TrimSpace(workers.String())
	o.good("applied")
	l.record("PASS", "apply", fmt.Sprintf("cluster %s, %s worker(s)", l.cluster, l.workers))

	o.step("3/8  terraform plan, THE MEASUREMENT")
	o.say("%s   Everything else is setup. This is the claim: a plan straight after an\n   apply, with the configuration untouched, must report no changes. Exit 0\n   means no changes, 2 means changes, 1 means error.%s", o.dim, o.rset)
	switch code := l.clusterTF(ctx, o.out, l.workers, "plan", flagDetailedExitcode); code {
	case 0:
		o.good("exit 0, no changes. The round trip held against a real server.")
		l.record("PASS", "replan", "exit 0, no changes")
	case 2:
		return l.failed("replan", "exit 2, plan proposes changes after a no-op apply", "exit 2: the plan proposes changes after an apply that changed nothing.\n   That is a real finding. Read the diff above: if the provider is wrong, fix the\n   provider; if the contract is wrong, file it as a spec finding")
	default:
		return l.failed("replan", fmt.Sprintf("terraform plan exit %d", code), "terraform plan failed with exit %d", code)
	}

	o.step("4/8  The round trip, made visible")
	l.tf(ctx, o.out, "output", "cluster_type_round_trip")
	o.note("if those two strings differ and the plan above was still clean, the provider")
	o.note("is tolerating the platform's version resolution rather than proposing to")
	o.note("change an immutable field forever. That is the single most valuable result.")

	o.step("5/8  Scale the cluster, then plan again")
	n, err := strconv.Atoi(l.workers)
	if err != nil {
		return l.failed("apply", "worker_nodes is "+l.workers, "the apply's worker_nodes output is %q, not a number", l.workers)
	}
	scaled := strconv.Itoa(n + 1)
	o.note("worker pool %s to %s nodes", l.workers, scaled)
	code, scaleLog := l.toFile(ctx, "scale.txt", scaled, "apply", flagAutoApprove)
	switch {
	case code == 0:
		if replan := l.clusterTF(ctx, io.Discard, scaled, "plan", flagDetailedExitcode); replan != 0 {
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

	o.step("6/8  Upgrade in place, then plan again")
	if skip != "" {
		o.warn("SKIPPED: %s", skip)
		l.record("SKIP", "upgrade", skip)
	} else if err := l.upgrade(ctx, up); err != nil {
		return err
	}

	o.step("7/8  Import, drop the cluster from state and adopt it back")
	var project struct{ ID string }
	if err := json.Unmarshal([]byte(l.output(ctx, "project")), &project); err != nil {
		return l.failed("import", "no project output", "could not read the project output: %v", err)
	}
	id := l.cluster
	if project.ID != "" {
		id = c.region + "/" + project.ID + "/" + l.cluster
	}
	if l.tf(ctx, io.Discard, "state", "rm", provider.ResourceName("kubernetes_cluster")+".live") != 0 {
		return l.failed("import", "state rm failed", "could not remove the cluster from state")
	}
	l.outOfState = id
	o.note("removed from state; the cluster still exists on the platform")
	if l.clusterTF(ctx, io.Discard, l.workers, "import", provider.ResourceName("kubernetes_cluster")+".live", id) != 0 {
		return l.failed("import", "terraform import failed", "terraform import failed")
	}
	l.outOfState = ""
	o.good("imported, state rebuilt from the platform alone")
	switch code, plan := l.toFile(ctx, "import-plan.txt", l.workers, "plan", flagDetailedExitcode); code {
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
		if applyExit, log := l.toFile(ctx, "import-reconcile.txt", l.workers, "apply", flagAutoApprove); applyExit != 0 {
			return l.failed("import", "reconciling apply failed", "the reconciling apply failed. Full output: %s", log)
		}
		switch replanExit, log := l.toFile(ctx, "import-reconciled-plan.txt", l.workers, "plan", flagDetailedExitcode); replanExit {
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

	o.step("8/8  terraform destroy")
	if keep {
		if l.writeKeptVars() == nil {
			o.warn("LIVE_KEEP=1, not destroying %s. Its variables are in %s", l.cluster, filepath.Join(l.runDir, keptVarsFile))
		} else {
			o.warn("LIVE_KEEP=1, not destroying %s, but %s could not be written", l.cluster, filepath.Join(l.runDir, keptVarsFile))
		}
		l.record("SKIP", "destroy", "LIVE_KEEP=1")
		*destroyed = true
	} else {
		if l.clusterTF(ctx, o.out, l.workers, "destroy", flagAutoApprove) != 0 {
			return l.failed("destroy", "terraform destroy failed", "terraform destroy failed. %s may still exist on %s", l.cluster, c.host)
		}
		o.good("destroyed")
		l.record("PASS", "destroy", "")
		*destroyed = true
	}

	o.step("Results")
	results := []byte(readText(l.results))
	o.say("%s", results)
	if bytes.Contains(results, []byte("\nFAIL")) {
		return fail("FAIL, against %s. See the lines above", c.host)
	}
	o.say("%s, against %s, a real control plane. No fake anywhere in this run.\n", o.bold(o.green+"PASS"), c.host)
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
			off, lim := pageOf(n)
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
	code, plan := l.toFile(ctx, "upgrade-plan.txt", l.workers, "plan")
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
	if applied, log := l.toFile(ctx, "upgrade.txt", l.workers, "apply", flagAutoApprove); applied != 0 {
		return l.failed("upgrade", "the upgrade apply failed, see "+log, "the upgrade apply failed. Full output: %s", log)
	}
	var trip struct{ Returned string }
	if err := json.Unmarshal([]byte(l.output(ctx, "cluster_type_round_trip")), &trip); err != nil {
		return l.failed("upgrade", "no cluster_type_round_trip output", "could not read the cluster_type_round_trip output: %v", err)
	}
	if !strings.HasSuffix(trip.Returned, "/versions/"+up.to) {
		return l.failed("upgrade", fmt.Sprintf("after the apply the platform reports %s, not version %s", trip.Returned, up.toN),
			"the upgrade applied but the platform reports %s, not .../versions/%s", trip.Returned, up.to)
	}
	o.good("the platform now reports %s", trip.Returned)
	if replan := l.clusterTF(ctx, io.Discard, l.workers, "plan", flagDetailedExitcode); replan != 0 {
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
	code, plan = l.toFile(ctx, "head-plan.txt", l.workers, "plan")
	switch {
	case code != 0:
		return l.failed(headRef, "plan with the unversioned reference failed, see "+plan, "the plan with the unversioned reference failed. Full output: %s", plan)
	case plansReplacement(plan):
		return l.failed(headRef, "the unversioned reference plans a REPLACEMENT", "moving to the unversioned reference plans REPLACING the cluster. Full output: %s", plan)
	}
	if l.clusterTF(ctx, io.Discard, l.workers, "apply", flagAutoApprove) != 0 {
		return l.failed(headRef, "apply with the unversioned reference failed", "the apply with the unversioned reference failed")
	}
	if replan := l.clusterTF(ctx, io.Discard, l.workers, "plan", flagDetailedExitcode); replan != 0 {
		return l.failed(headRef, fmt.Sprintf("re-plan with the unversioned reference exit %d", replan), "the unversioned reference does not plan clean after its apply (exit %d)", replan)
	}
	l.tf(ctx, o.out, "output", "cluster_type_round_trip")
	o.good("the unversioned reference holds against the platform's pinned answer")
	l.record("PASS", headRef, "in-place to the unversioned reference, re-plan exit 0")
	l.vars["cluster_type_version"] = up.to
	return nil
}
