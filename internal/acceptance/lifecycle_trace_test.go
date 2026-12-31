package acceptance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// The lifecycle trace harness. Each scenario drives the real CLI against the
// stand-in through a recording proxy and writes what the provider did into
// one golden file under testdata/lifecycle: every request the provider sent
// (method, path, status, body), every diagnostic Terraform printed (severity,
// address, summary, detail, in order), each command's exit code, the planned
// actions, replace paths and unknown values of saved plans, and the public
// state, private state and identity after each command. The replay fails on
// any difference, so a rewrite of the cluster lifecycle can be held to the
// behavior it replaces. `-update-lifecycle` rewrites the files.
//
// Reads advance the stand-in by one step. The number of identical polls that
// fit in a timeout is folded into "(repeated)". The stand-in's values (UIDs,
// execution IDs, takeover marks, times) are renamed by first appearance, <uid-1>, <time-1>.
var updateLifecycle = flag.Bool("update-lifecycle", false, "rewrite the lifecycle trace golden files")

// lifecycleTrace is one scenario in progress.
type lifecycleTrace struct {
	t           *testing.T
	c           *cliRun
	name        string
	project     string // set by ownProject
	step        int
	configLabel string

	mu       sync.Mutex
	requests []string
	// intercept can hold a request or close its connection before forwarding.
	intercept func(*http.Request) func(http.ResponseWriter, *http.Request)
	// edit may rewrite a stand-in answer before the provider sees it.
	edit func(*http.Response) error

	out   strings.Builder
	names map[string]string
	count map[string]int
}

func newLifecycleTrace(t *testing.T, name string) *lifecycleTrace {
	t.Helper()
	return newLifecycleTraceOf(t, name, newCLIRun(t), endpoint)
}

// newLifecycleTraceOf records what c sends to the fake at target.
func newLifecycleTraceOf(t *testing.T, name string, c *cliRun, target string) *lifecycleTrace {
	t.Helper()
	tr := &lifecycleTrace{t: t, c: c, name: name, names: map[string]string{}, count: map[string]int{}}
	upstream, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) { req.SetURL(upstream) },
		ModifyResponse: func(resp *http.Response) error {
			tr.mu.Lock()
			edit := tr.edit
			tr.mu.Unlock()
			if edit != nil {
				if err := edit(resp); err != nil {
					return err
				}
			}
			tr.record(resp.Request, resp.StatusCode)
			return nil
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			proxy.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			tr.t.Error("read request body:", err)
			http.Error(w, "could not read request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), traceBodyKey{}, body))
		tr.mu.Lock()
		intercept := tr.intercept
		tr.mu.Unlock()
		if intercept != nil {
			if handle := intercept(r); handle != nil {
				tr.record(r, 0)
				handle(w, r)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	tr.c.addEnv(provider.EnvVar("ENDPOINT"), server.URL)
	return tr
}

// traceBodyKey carries a request's body from the proxy's handler to the
// recorder, which sees the forwarded copy.
type traceBodyKey struct{}

// record adds one request to the trace. Status 0 is one the hook held.
func (tr *lifecycleTrace) record(r *http.Request, status int) {
	if !strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasSuffix(r.URL.Path, "/auth/token") {
		return // token mints, which carry the secret, and the stand-in's own controls
	}
	body, ok := r.Context().Value(traceBodyKey{}).([]byte)
	if !ok {
		tr.t.Error("request body missing from recorder context")
		return
	}
	line := r.Method + " " + r.URL.RequestURI()
	if status == 0 {
		line += " -> held"
	} else {
		line += fmt.Sprintf(" -> %d", status)
	}
	if len(bytes.TrimSpace(body)) > 0 {
		line += " " + canonicalJSON(body)
	}
	tr.mu.Lock()
	tr.requests = append(tr.requests, line)
	tr.mu.Unlock()
}

// canonicalJSON is body with sorted keys, or as sent when it isn't JSON.
func canonicalJSON(body []byte) string {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return string(body)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return string(body)
	}
	return string(out)
}

func (tr *lifecycleTrace) setIntercept(intercept func(*http.Request) func(http.ResponseWriter, *http.Request)) {
	tr.mu.Lock()
	tr.intercept = intercept
	tr.mu.Unlock()
}

func (tr *lifecycleTrace) setEdit(edit func(*http.Response) error) {
	tr.mu.Lock()
	tr.edit = edit
	tr.mu.Unlock()
}

// note adds a line the scenario wants in the trace, such as what it changed
// on the stand-in between two commands.
func (tr *lifecycleTrace) note(format string, args ...any) {
	fmt.Fprintf(&tr.out, "# "+format+"\n", args...)
}

// config writes main.tf and names the configuration in the trace.
func (tr *lifecycleTrace) config(label, hcl string) {
	tr.c.write(hcl)
	tr.configLabel = label
	fmt.Fprintf(&tr.out, "\n== config %s\n", label)
}

// jsonCommands are the commands that take -json.
var jsonCommands = map[string]bool{"plan": true, "apply": true, "destroy": true, "refresh": true}

// command keeps Terraform's files local to the scenario and leaves its
// calls out of the testing matrix.
func (tr *lifecycleTrace) command(args ...string) *exec.Cmd {
	cmd := tr.c.command(args...)
	env := cmd.Env[:0]
	for _, kv := range cmd.Env {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case testmatrix.RecordEnv, testmatrix.TestEnv, "TF_DATA_DIR", "TF_PLUGIN_CACHE_DIR":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	return cmd
}

// run runs one terraform command and records it. during, when set, runs once
// the command has started, for a scenario that signals it.
func (tr *lifecycleTrace) run(args ...string) int {
	tr.t.Helper()
	return tr.runWith(nil, args...)
}

func (tr *lifecycleTrace) runWith(started func(*exec.Cmd), args ...string) int {
	tr.t.Helper()
	tr.step++
	full := []string{args[0], "-no-color"}
	if jsonCommands[args[0]] {
		full = append(full, "-json")
	}
	full = append(full, args[1:]...)
	tr.mu.Lock()
	tr.requests = nil
	tr.mu.Unlock()
	cmd := tr.command(full...)
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stdout
	if err := cmd.Start(); err != nil {
		tr.t.Fatal(err)
	}
	if started != nil {
		started(cmd)
	}
	err := cmd.Wait()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		tr.t.Fatalf("terraform %v: %v", args, err)
	}
	fmt.Fprintf(&tr.out, "\n== terraform %s\nexit %d\n", strings.Join(args, " "), code)
	tr.mu.Lock()
	requests := slices.Clone(tr.requests)
	tr.mu.Unlock()
	output := stdout.String()
	timedOut := jsonCommands[args[0]] && lifecycleTimedOut(output)
	tr.writeRequests(requests, timedOut)
	if jsonCommands[args[0]] {
		tr.writeJSONOutput(output)
	} else {
		tr.writeTextOutput(output)
	}
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-out=") {
			tr.writePlan(strings.TrimPrefix(a, "-out="))
		}
	}
	tr.writeState()
	if code == 0 && args[0] == "apply" {
		tr.checkRefreshOnly(args)
	}
	return code
}

// signalAfter waits for the proxy to record the request before signalling Terraform.
func (tr *lifecycleTrace) signalAfter(prefix string, signal os.Signal) func(*exec.Cmd) {
	return func(cmd *exec.Cmd) {
		if testwait.Within(tr.t.Context(), time.Minute, 5*time.Millisecond, func(context.Context) bool {
			tr.mu.Lock()
			defer tr.mu.Unlock()
			return slices.ContainsFunc(tr.requests, func(l string) bool { return strings.HasPrefix(l, prefix) })
		}) {
			if err := cmd.Process.Signal(signal); err != nil {
				tr.t.Error(err)
			}
			return
		}
		tr.t.Errorf("never saw %q", prefix)
		if err := cmd.Process.Kill(); err != nil {
			tr.t.Error(err)
		}
	}
}

func (tr *lifecycleTrace) expect(code int, args ...string) {
	tr.t.Helper()
	start := tr.out.Len()
	if got := tr.run(args...); got != code {
		tr.t.Errorf("terraform %v exited %d, want %d\n%s", args, got, code, tr.out.String()[start:])
	}
}

func (tr *lifecycleTrace) writeRequests(requests []string, timedOut bool) {
	tr.out.WriteString("requests:\n")
	lines := make([]string, len(requests))
	for i, line := range requests {
		lines[i] = tr.normalize(line)
	}
	for _, line := range foldRepeats(lines, timedOut) {
		tr.out.WriteString("  " + line + "\n")
	}
}

// foldRepeats marks identical GET cycles once. A cluster timeout can also
// leave the first GET of a repeated cycle when the event read runs out of time.
func foldRepeats(lines []string, timedOut bool) []string {
	var out []string
	for i := 0; i < len(lines); {
		folded := false
		for k := 1; k <= 3 && !folded; k++ {
			if i < k || i+k > len(lines) {
				continue
			}
			if slices.Equal(lines[i-k:i], lines[i:i+k]) && !slices.ContainsFunc(lines[i:i+k], func(line string) bool {
				return !strings.HasPrefix(line, "GET ")
			}) {
				if len(out) == 0 || out[len(out)-1] != "(repeated)" {
					out = append(out, "(repeated)")
				}
				i += k
				if timedOut && k == 2 && endsWithPartialClusterPoll(lines[i-2], lines[i-1], lines[i:]) {
					i++
				}
				folded = true
			}
		}
		if !folded {
			out = append(out, lines[i])
			i++
		}
	}
	return out
}

func endsWithPartialClusterPoll(cluster, events string, rest []string) bool {
	if len(rest) == 0 || rest[0] != cluster {
		return false
	}
	request, ok := strings.CutSuffix(cluster, " -> 200")
	if !ok || !strings.Contains(request, "/compute/clusters/") ||
		!strings.HasPrefix(events, request+"/runtime/events?after=") ||
		!strings.HasSuffix(events, "&limit=500 -> 200") {
		return false
	}
	tail := rest[1:]
	if len(tail) > 0 && tail[0] == request+"/runtime/events?limit=500&level=warn&level=error -> 200" {
		tail = tail[1:]
	}
	// A create kept at its deadline then reads what a refresh would.
	return !slices.ContainsFunc(tail, func(line string) bool { return !keptCreateLookup(line) })
}

// keptCreateLookup is a read a kept cluster create makes after its wait: the
// bound ClusterType version, or the cluster's VPC.
func keptCreateLookup(line string) bool {
	request, ok := strings.CutSuffix(line, " -> 200")
	return ok && strings.HasPrefix(request, "GET ") &&
		(strings.Contains(request, "/compute/cluster-types/") && strings.Contains(request, "/versions/") ||
			strings.Contains(request, "/networking/vpcs?"))
}

func lifecycleTimedOut(output string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		var event struct {
			Type       string                  `json:"type"`
			Diagnostic struct{ Detail string } `json:"diagnostic"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "diagnostic" {
			continue
		}
		detail := event.Diagnostic.Detail
		if strings.HasPrefix(detail, "timed out waiting for the operation to settle: waited ") ||
			strings.HasPrefix(detail, "The create timeout expired with the cluster ") ||
			strings.HasPrefix(detail, "The wait ended shortly before `timeouts.create` with the cluster ") {
			return true
		}
	}
	return false
}

// writeJSONOutput keeps the machine-readable messages that say what the
// provider decided: diagnostics, planned changes, drift and the summary.
//
// Terraform can print diagnostics from different addresses in either order,
// even when one read depends on the other and the requests come out in a
// fixed order (destroy-after-vpc-release did, 6 runs in 30). Each
// run of addressed diagnostics with no other kept line between them is
// written sorted by address. The order within one address is the provider's
// and stays. A diagnostic with no address stays where Terraform put it and
// ends the run.
//
// Terraform's stop hook (hook_stop.go:133-136) can be set before or between
// two apply hooks (node_resource_apply_instance.go:380-381). This changes how
// many times Terraform reports "execution halted". Write consecutive copies
// of that diagnostic once.
func (tr *lifecycleTrace) writeJSONOutput(stream string) {
	tr.out.WriteString("output:\n")
	halt := traceDiagnostic{Severity: "error", Summary: "execution halted"}
	var run []traceDiagnostic
	// flush normalizes after sorting, so placeholder numbers such as <uid-2>
	// follow the written order, not the arrival order.
	flush := func() {
		tr.writeDiagnostics(run)
		run = run[:0]
	}
	defer flush()
	previousHalt := false
	for _, line := range strings.Split(stream, "\n") {
		followsHalt := previousHalt
		previousHalt = false
		var m struct {
			Type       string           `json:"type"`
			Diagnostic *traceDiagnostic `json:"diagnostic"`
			Change     *struct {
				Resource struct{ Addr string } `json:"resource"`
				Action   string                `json:"action"`
				Reason   string                `json:"reason"`
			} `json:"change"`
			Changes map[string]any `json:"changes"`
			Message string         `json:"@message"`
		}
		if json.Unmarshal([]byte(line), &m) != nil {
			if strings.TrimSpace(line) != "" {
				flush()
				tr.out.WriteString("  text: " + tr.normalize(line) + "\n")
			}
			continue
		}
		switch m.Type {
		case "diagnostic":
			previousHalt = writeTraceDiagnostic(m.Diagnostic, halt, followsHalt, &run, flush)
		case "planned_change", "resource_drift":
			flush()
			fmt.Fprintf(&tr.out, "  %s %s %s %s\n", m.Type, m.Change.Resource.Addr, m.Change.Action, m.Change.Reason)
		case "change_summary":
			flush()
			tr.out.WriteString("  " + tr.normalize(m.Message) + "\n")
		}
	}
}

type traceDiagnostic struct{ Severity, Summary, Detail, Address string }

func (tr *lifecycleTrace) writeDiagnostics(run []traceDiagnostic) {
	sort.SliceStable(run, func(i, j int) bool { return run[i].Address < run[j].Address })
	for _, d := range run {
		fmt.Fprintf(&tr.out, "  %s [%s] %s\n", d.Severity, d.Address, tr.normalize(d.Summary))
		for _, l := range strings.Split(tr.normalize(d.Detail), "\n") {
			tr.out.WriteString("    | " + l + "\n")
		}
	}
}

func writeTraceDiagnostic(d *traceDiagnostic, halt traceDiagnostic, followsHalt bool, run *[]traceDiagnostic, flush func()) bool {
	if d.Summary == "Provider development overrides are in effect" {
		return false
	}
	if d.Address != "" {
		*run = append(*run, *d)
		return false
	}
	previousHalt := *d == halt
	if !previousHalt || !followsHalt {
		flush()
		*run = append(*run, *d)
		flush()
	}
	return previousHalt
}

// writeTextOutput keeps a text command's Error and Warning blocks.
func (tr *lifecycleTrace) writeTextOutput(out string) {
	tr.out.WriteString("output:\n")
	keep := false
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(strings.TrimLeft(line, "│╷╵ "))
		if strings.HasPrefix(trimmed, "Error:") || strings.HasPrefix(trimmed, "Warning:") {
			keep = true
		}
		if keep && trimmed != "" {
			tr.out.WriteString("  " + tr.normalize(trimmed) + "\n")
		}
	}
}

// writePlan records a saved plan's changes: actions, why, replace paths and
// which values stay unknown.
func (tr *lifecycleTrace) writePlan(file string) {
	if _, err := os.Stat(filepath.Join(tr.c.dir, file)); err != nil {
		tr.out.WriteString("plan: none saved\n")
		return
	}
	out, err := tr.command("show", "-json", file).Output()
	if err != nil {
		tr.t.Fatalf("show -json %s: %v", file, err)
	}
	var plan struct {
		ResourceChanges []struct {
			Address string
			Change  struct {
				Actions      []string        `json:"actions"`
				ReplacePaths json.RawMessage `json:"replace_paths"`
				AfterUnknown map[string]any  `json:"after_unknown"`
			} `json:"change"`
			ActionReason string `json:"action_reason"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(out, &plan); err != nil {
		tr.t.Fatal(err)
	}
	tr.out.WriteString("plan:\n")
	for _, rc := range plan.ResourceChanges {
		paths := rc.Change.ReplacePaths
		if len(paths) == 0 {
			paths = json.RawMessage("null")
		}
		fmt.Fprintf(&tr.out, "  %s %v %s replace=%s\n", rc.Address, rc.Change.Actions, rc.ActionReason, paths)
		var unknown []string
		flattenTrue("", rc.Change.AfterUnknown, &unknown)
		sort.Strings(unknown)
		fmt.Fprintf(&tr.out, "    unknown: %s\n", strings.Join(unknown, " "))
	}
}

// flattenTrue lists the paths in an after_unknown tree that are true.
func flattenTrue(prefix string, v any, into *[]string) {
	switch x := v.(type) {
	case bool:
		if x {
			*into = append(*into, prefix)
		}
	case map[string]any:
		for k, e := range x {
			flattenTrue(strings.TrimPrefix(prefix+"."+k, "."), e, into)
		}
	case []any:
		for i, e := range x {
			flattenTrue(fmt.Sprintf("%s[%d]", prefix, i), e, into)
		}
	}
}

// writeState records every managed instance: status, attributes, private
// state and identity.
func (tr *lifecycleTrace) writeState() {
	out, err := tr.command("state", "pull").Output()
	if err != nil {
		tr.t.Fatalf("state pull: %v", err)
	}
	tr.out.WriteString("state:\n")
	if len(bytes.TrimSpace(out)) == 0 {
		tr.out.WriteString("  (no state)\n")
		return
	}
	var st struct {
		Resources []struct {
			Mode, Type, Name string
			Instances        []struct {
				IndexKey   json.RawMessage `json:"index_key"`
				Status     string          `json:"status"`
				Attributes map[string]any  `json:"attributes"`
				Private    string          `json:"private"`
				Identity   json.RawMessage `json:"identity"`
			}
		}
	}
	if err := json.Unmarshal(out, &st); err != nil {
		tr.t.Fatal(err)
	}
	rows := 0
	for _, r := range st.Resources {
		for _, in := range r.Instances {
			rows++
			address := r.Type + "." + r.Name
			if r.Mode == "data" {
				address = "data." + address
			}
			if len(in.IndexKey) > 0 {
				address += "[" + string(in.IndexKey) + "]"
			}
			fmt.Fprintf(&tr.out, "  %s status=%q\n", address, in.Status)
			// Terraform lists a write-only schema placeholder even when no token is recorded.
			if r.Type == networkType && in.Attributes["create_token"] == nil {
				delete(in.Attributes, "create_token")
			}
			var attrs []string
			flattenValues(tr.t, "", in.Attributes, &attrs)
			sort.Strings(attrs)
			for _, a := range attrs {
				tr.out.WriteString("    " + tr.normalize(a) + "\n")
			}
			if raw, err := base64.StdEncoding.DecodeString(in.Private); err == nil && len(raw) > 0 {
				var private map[string]json.RawMessage
				if json.Unmarshal(raw, &private) == nil {
					keys := make([]string, 0, len(private))
					for k := range private {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						v := string(private[k])
						var encoded []byte
						if json.Unmarshal(private[k], &encoded) == nil {
							v = string(encoded)
						}
						if k == "cluster_create" {
							// Sharing tests check this marker separately from the lifecycle trace.
							if record, ok := strings.CutSuffix(v, `,"tokenless":true}`); ok {
								v = record + "}"
							}
						}
						tr.out.WriteString("    private " + k + " = " + tr.normalize(v) + "\n")
					}
				}
			}
			if len(in.Identity) > 0 {
				tr.out.WriteString("    identity " + tr.normalize(canonicalJSON(in.Identity)) + "\n")
			}
		}
	}
	if rows == 0 {
		tr.out.WriteString("  (no managed rows)\n")
	}
}

// flattenValues lists a state value tree as path = JSON lines.
func flattenValues(t *testing.T, prefix string, v any, into *[]string) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 && prefix != "" {
			*into = append(*into, prefix+" = {}")
		}
		for k, e := range x {
			flattenValues(t, strings.TrimPrefix(prefix+"."+k, "."), e, into)
		}
	case []any:
		if len(x) == 0 {
			*into = append(*into, prefix+" = []")
		}
		for i, e := range x {
			flattenValues(t, fmt.Sprintf("%s[%d]", prefix, i), e, into)
		}
	default:
		*into = append(*into, prefix+" = "+string(mustJSON(t, x)))
	}
}

var (
	traceUUID = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	traceTime = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	// A SHA-256 digest, such as of a per-call create token.
	traceDigest = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	// The per-call create token, 16 random bytes in hex after its prefix.
	traceToken = regexp.MustCompile(`\b(v2-)?[0-9a-f]{32}\b`)
	// The stand-in's execution IDs, numbered across every object it holds.
	traceExecution   = regexp.MustCompile(`\b[a-z0-9-]+-op-\d+\b`)
	traceVPCGroup    = regexp.MustCompile(`-[0-9a-f]{8}-default\b`)
	traceEndpoint    = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)
	traceTempDir     = regexp.MustCompile(`/(private/)?var/folders/[^ "]+|/tmp/[^ "]+`)
	traceOperationID = regexp.MustCompile(`Operation id: [A-Z2-7]{26}\b`)
	// traceTakeover matches a timestamp followed by a hyphen and 26 base32
	// characters.
	traceTakeover = regexp.MustCompile(`\b\d{8}T\d{6}\.\d{9}-[A-Z2-7]{26}\b`)
	// A request ID the provider quotes from the stand-in's answers.
	traceRequestID = regexp.MustCompile(`(request[ _-]?[iI][dD]:? ?)[0-9a-zA-Z-]{6,}`)
)

// normalize renames the values the stand-in mints, in order of first
// appearance across the whole trace, so a trace that reuses a UID shows the
// same name and one that mints a new one shows a new name.
// ownProject runs the trace in a project of its own, which the golden shows as
// accProject. The plan of a create names what a stopped create left in the same
// project, and other tests leave such objects on purpose.
func (tr *lifecycleTrace) ownProject() {
	tr.t.Helper()
	tr.project = ownProject(tr.t, "trace-"+tr.name)
	tr.c.addEnv(provider.EnvVar("PROJECT"), tr.project)
}

func (tr *lifecycleTrace) normalize(s string) string {
	if tr.project != "" {
		s = strings.ReplaceAll(s, tr.project, accProject)
	}
	s = traceEndpoint.ReplaceAllString(s, "<endpoint>")
	s = traceTempDir.ReplaceAllString(s, "<tmp>")
	s = traceUUID.ReplaceAllStringFunc(s, func(v string) string { return tr.rename("uid", v) })
	s = traceDigest.ReplaceAllStringFunc(s, func(v string) string { return tr.rename("digest", v) })
	s = traceToken.ReplaceAllStringFunc(s, func(v string) string { return tr.rename("token", v) })
	s = traceExecution.ReplaceAllStringFunc(s, func(v string) string { return tr.rename("execution", v) })
	s = traceVPCGroup.ReplaceAllStringFunc(s, func(v string) string {
		return "-" + tr.rename("group", v) + "-default"
	})
	s = traceTime.ReplaceAllStringFunc(s, func(v string) string { return tr.rename("time", v) })
	s = traceOperationID.ReplaceAllStringFunc(s, func(line string) string {
		const prefix = "Operation id: "
		return prefix + tr.rename("operation", strings.TrimPrefix(line, prefix))
	})
	s = traceTakeover.ReplaceAllStringFunc(s, func(v string) string { return tr.rename("takeover", v) })
	s = traceRequestID.ReplaceAllString(s, "${1}<request-id>")
	return s
}

func (tr *lifecycleTrace) rename(kind, v string) string {
	if n, ok := tr.names[v]; ok {
		return n
	}
	tr.count[kind]++
	n := fmt.Sprintf("<%s-%d>", kind, tr.count[kind])
	tr.names[v] = n
	return n
}

// compare checks the trace against its golden file, or rewrites the file
// under -update-lifecycle.
func (tr *lifecycleTrace) compare() {
	tr.t.Helper()
	path := filepath.Join("testdata", "lifecycle", tr.name+".golden")
	lines := strings.Split(strings.TrimLeft(tr.out.String(), "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	got := strings.Join(lines, "\n")
	if *updateLifecycle {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			tr.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			tr.t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		tr.t.Fatalf("no golden trace for %s (run with -update-lifecycle): %v", tr.name, err)
	}
	if d := lineDiff(string(want), got); d != "" {
		tr.t.Errorf("trace %s differs from %s (- golden, + now):\n%s", tr.name, path, d)
	}
}

// lineDiff shows the lines between the common head and tail of want and got,
// with three lines of context, or "" when they match.
func lineDiff(want, got string) string {
	if want == got {
		return ""
	}
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	head := 0
	for head < len(w) && head < len(g) && w[head] == g[head] {
		head++
	}
	tail := 0
	for tail < len(w)-head && tail < len(g)-head && w[len(w)-1-tail] == g[len(g)-1-tail] {
		tail++
	}
	var b strings.Builder
	for i := max(0, head-3); i < head; i++ {
		b.WriteString("  " + w[i] + "\n")
	}
	for _, l := range w[head : len(w)-tail] {
		b.WriteString("- " + l + "\n")
	}
	for _, l := range g[head : len(g)-tail] {
		b.WriteString("+ " + l + "\n")
	}
	for i := len(w) - tail; i < min(len(w), len(w)-tail+3); i++ {
		b.WriteString("  " + w[i] + "\n")
	}
	return b.String()
}
