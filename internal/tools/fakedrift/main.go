package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: fakedrift record|compare [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "record":
		err = record(os.Args[2:])
	case "compare":
		var clean bool
		clean, err = compare(os.Args[2:], os.Stdout)
		if err == nil && !clean {
			os.Exit(1)
		}
	default:
		err = fmt.Errorf("unknown command %q, want record or compare", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakedrift:", err)
		os.Exit(2)
	}
}

type exchange struct {
	Method    string   `json:"method"`
	Path      string   `json:"path"`
	Status    int      `json:"status"`
	Request   []string `json:"request,omitempty"`
	Response  []string `json:"response,omitempty"`
	UpgradeTo string   `json:"upgradeTo,omitempty"`
}

func record(args []string) error {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	upstream := fs.String("upstream", "", "the API to forward to")
	listen := fs.String("listen", "127.0.0.1:0", "where to listen")
	out := fs.String("out", "", "the new recording to create")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *upstream == "" || *out == "" {
		return fmt.Errorf("record needs -upstream and -out")
	}
	target, err := url.Parse(*upstream)
	if err != nil {
		return err
	}
	// Exclusive creation refuses existing files, including dangling symlinks.
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var mu sync.Mutex
	write := func(e exchange) error {
		line, merr := json.Marshal(e)
		if merr != nil {
			return merr
		}
		mu.Lock()
		defer mu.Unlock()
		_, werr := f.Write(append(line, '\n'))
		return werr
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	fmt.Printf("http://%s\n", ln.Addr())
	server := &http.Server{
		Handler:           recorder(target, write),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return server.Serve(ln)
}

func recorder(target *url.URL, write func(exchange) error) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = k0rdent.PaceHardwareMints(nil, os.Getenv)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("http: proxy error: %v", err)
		e := exchange{Method: r.Method, Path: r.URL.Path}
		if e.isClusterUpgrade() {
			if writeErr := write(e); writeErr != nil {
				log.Printf("fakedrift could not record %s %s: %v", e.Method, e.Path, writeErr)
			}
		}
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
			// The request never reached the API. Keep the failure at the transport layer.
			if conn, _, hijackErr := http.NewResponseController(w).Hijack(); hijackErr == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusBadGateway)
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		e := exchange{Method: resp.Request.Method, Path: resp.Request.URL.Path, Status: resp.StatusCode, Response: shapeOf(body)}
		if sent, ok := resp.Request.Context().Value(sentKey{}).([]byte); ok {
			e.Request = shapeOf(sent)
			e.recordUpgradeTarget(sent)
		}
		if err := write(e); err != nil {
			return fmt.Errorf("fakedrift could not record %s %s: %w", e.Method, e.Path, err)
		}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "fakedrift requires a loopback Host", http.StatusForbidden)
			return
		}
		if r.Body != nil {
			sent, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(sent))
			r = r.WithContext(contextWith(r, sent))
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	})
}

func (e *exchange) recordUpgradeTarget(sent []byte) {
	if !e.isClusterUpgrade() {
		return
	}
	// Record only the explicit version UUID. All other request values stay out.
	var body struct{ ClusterTypeVersionID uuid.UUID }
	if json.Unmarshal(sent, &body) == nil && body.ClusterTypeVersionID != uuid.Nil {
		e.UpgradeTo = body.ClusterTypeVersionID.String()
	}
}

func (e *exchange) isClusterUpgrade() bool {
	return e.Method == http.MethodPost && strings.Contains(e.Path, "/compute/clusters/") && strings.HasSuffix(e.Path, "/upgrade")
}

func loopbackHost(authority string) bool {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		host = authority
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			return net.ParseIP(host[1 : len(host)-1]).IsLoopback()
		}
	} else if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return false
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

type sentKey struct{}

func contextWith(r *http.Request, sent []byte) context.Context {
	return context.WithValue(r.Context(), sentKey{}, sent)
}

func shapeOf(body []byte) []string {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	set := map[string]bool{}
	walk("$", v, set)
	return sorted(set)
}

func walk(path string, v any, set map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		set[path+" object"] = true
		for k, child := range x {
			walk(path+"."+k, child, set)
		}
	case []any:
		set[path+" array"] = true
		for _, child := range x {
			walk(path+"[]", child, set)
		}
	case string:
		set[path+" string"] = true
	case json.Number:
		set[path+" number"] = true
	case bool:
		set[path+" bool"] = true
	case nil:
		set[path+" null"] = true
	}
}

func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type acceptedDiff struct {
	Operation string `json:"operation"`
	Field     string `json:"field"`
	Side      string `json:"side"`
	Landscape string `json:"landscape,omitempty"`
	// InFlight marks a field that the API sends only while an operation runs. A
	// run's reads can miss that moment, so the line isn't stale without a match.
	InFlight bool   `json:"in_flight,omitempty"`
	Reason   string `json:"reason"`
	used     bool
}

func (a *acceptedDiff) appliesTo(landscape string) bool {
	return a.Landscape == "" || a.Landscape == landscape
}

func (a *acceptedDiff) excuses(op string, d difference, landscape string) bool {
	if !a.appliesTo(landscape) || a.Operation != op || a.Side != d.side {
		return false
	}
	if prefix, ok := strings.CutSuffix(a.Field, "*"); ok {
		return strings.HasPrefix(d.field, prefix)
	}
	return a.Field == d.field
}

func compare(args []string, stdout io.Writer) (bool, error) {
	w := cliout.New(stdout)
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	spec := fs.String("spec", "", "the OpenAPI spec whose path templates name the operations")
	fakeFile := fs.String("fake", "", "the fake's recording")
	realFile := fs.String("real", "", "the real API's recording")
	acceptedFile := fs.String("accepted", "", "the differences accepted as data, not drift")
	landscape := fs.String("landscape", "", "the landscape the real recording came from, kind or hardware: an accepted line for another landscape is neither matched nor stale")
	partial := fs.Bool("partial", false, "the recordings cover only some operations, so list the accepted lines they didn't show instead of failing on them")
	if err := fs.Parse(args); err != nil {
		return false, err
	}
	if *spec == "" || *fakeFile == "" || *realFile == "" {
		return false, fmt.Errorf("compare needs -spec, -fake and -real")
	}
	switch *landscape {
	case "", "kind", "hardware":
	default:
		return false, fmt.Errorf("compare's -landscape is %q, want kind or hardware", *landscape)
	}
	templates, err := pathTemplates(*spec)
	if err != nil {
		return false, err
	}
	fake, err := load(*fakeFile, templates)
	if err != nil {
		return false, err
	}
	actual, err := load(*realFile, templates)
	if err != nil {
		return false, err
	}
	accepted, err := readAccepted(*acceptedFile, *landscape)
	if err != nil {
		return false, err
	}
	return compareRecordings(w, fake, actual, accepted, *landscape, *partial)
}

func readAccepted(file, landscape string) ([]acceptedDiff, error) {
	if file == "" {
		return nil, nil
	}
	raw, err := cliout.ReadSelectedFile(file)
	if err != nil {
		return nil, err
	}
	var accepted []acceptedDiff
	if err := json.Unmarshal(raw, &accepted); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	for _, a := range accepted {
		switch {
		case a.Reason == "":
			return nil, fmt.Errorf("%s: %s %s has no reason", file, a.Operation, escapeField(a.Field))
		case a.Landscape != "" && a.Landscape != "kind" && a.Landscape != "hardware":
			return nil, fmt.Errorf("%s: %s %s names landscape %q, and the landscapes are kind and hardware", file, a.Operation, escapeField(a.Field), a.Landscape)
		case a.InFlight && a.Side != "real":
			return nil, fmt.Errorf("%s: %s %s is in_flight, which is for a field that the real API answers", file, a.Operation, escapeField(a.Field))
		case a.Landscape != "" && landscape == "":
			return nil, fmt.Errorf("%s: %s %s is for the %s landscape, so compare needs -landscape kind or hardware to judge it", file, a.Operation, escapeField(a.Field), a.Landscape)
		}
	}
	return accepted, nil
}

func compareRecordings(w *cliout.Writer, fake, actual map[string]fields, accepted []acceptedDiff, landscape string, partial bool) (bool, error) {
	counts := compareOperations(w, fake, actual, accepted, landscape)
	stale, unseen := unusedAcceptances(w, accepted, landscape, partial)
	w.Printf("\n%d operations compared, %d unexcused differences, %d accepted, %d stale accepted lines", counts.compared, counts.unexcused, counts.excused, stale)
	if partial {
		w.Printf(", %d not seen", unseen)
	}
	w.Println()
	if len(counts.onlyReal) > 0 {
		w.Printf("recorded on the real API only, so not compared:\n  %s\n", strings.Join(counts.onlyReal, "\n  "))
	}
	if len(counts.onlyFake) > 0 {
		w.Printf("recorded on the fake only, so not compared:\n  %s\n", strings.Join(counts.onlyFake, "\n  "))
	}
	return counts.compared > 0 && counts.unexcused == 0 && stale == 0, w.Err()
}

type comparison struct {
	onlyFake, onlyReal           []string
	compared, unexcused, excused int
}

func compareOperations(w *cliout.Writer, fake, actual map[string]fields, accepted []acceptedDiff, landscape string) comparison {
	var counts comparison
	for _, op := range mergedKeys(fake, actual) {
		f, inFake := fake[op]
		r, inReal := actual[op]
		switch {
		case !inReal:
			counts.onlyFake = append(counts.onlyFake, op)
			continue
		case !inFake:
			counts.onlyReal = append(counts.onlyReal, op)
			continue
		}
		counts.compared++
		for _, d := range diff(f, r) {
			if excusedBy(accepted, op, d, landscape) {
				counts.excused++
				continue
			}
			counts.unexcused++
			w.Printf("%s\n  %s: %s\n", op, escapeField(d.field), d.what)
		}
	}
	return counts
}

func excusedBy(accepted []acceptedDiff, op string, d difference, landscape string) bool {
	for i := range accepted {
		if accepted[i].excuses(op, d, landscape) {
			accepted[i].used = true
			return true
		}
	}
	return false
}

func unusedAcceptances(w *cliout.Writer, accepted []acceptedDiff, landscape string, partial bool) (int, int) {
	stale, unseen := 0, 0
	for _, a := range accepted {
		switch {
		case a.used:
		case a.InFlight:
		case !a.appliesTo(landscape):
		case partial:
			unseen++
			w.Printf("not seen in this partial run: %s %s (%s)\n", a.Operation, escapeField(a.Field), a.Side)
		default:
			stale++
			w.Printf("accepted, but no longer differs: %s %s (%s)\n", a.Operation, escapeField(a.Field), a.Side)
		}
	}

	return stale, unseen
}

func escapeField(field string) string {
	quoted := strconv.Quote(field)
	return quoted[1 : len(quoted)-1]
}

type fields map[string]map[string]bool

type difference struct{ field, side, what string }

func diff(fake, actual fields) []difference {
	var out []difference
	for _, field := range mergedKeys(fake, actual) {
		ft, rt := fake[field], actual[field]
		switch {
		case rt == nil:
			out = append(out, difference{field, "fake", "the fake answers it, the real API never did"})
		case ft == nil:
			out = append(out, difference{field, "real", "the real API answers it, the fake never did"})
		default:
			a, b := typesOf(ft), typesOf(rt)
			if a == b {
				continue
			}
			out = append(out, difference{field, "type", fmt.Sprintf("the fake answers %s, the real API %s", a, b)})
		}
	}
	return out
}

func mergedKeys[V any](a, b map[string]V) []string {
	keys := make([]string, 0, len(a)+len(b))
	keys = slices.AppendSeq(keys, maps.Keys(a))
	keys = slices.AppendSeq(keys, maps.Keys(b))
	slices.Sort(keys)
	return slices.Compact(keys)
}

func typesOf(t map[string]bool) string {
	return strings.Join(sorted(t), "|")
}

func load(file string, templates []template) (map[string]fields, error) {
	f, err := cliout.OpenSelectedFile(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]fields{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var e exchange
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		tmpl := match(templates, e.Path)
		if tmpl == "" {
			continue
		}
		op := fmt.Sprintf("%s %s %d", e.Method, tmpl, e.Status)
		if out[op] == nil {
			out[op] = fields{}
		}
		add := func(prefix string, shape []string) {
			for _, s := range shape {
				i := strings.LastIndexByte(s, ' ')
				field, typ := prefix+s[:i], s[i+1:]
				if out[op][field] == nil {
					out[op][field] = map[string]bool{}
				}
				out[op][field][typ] = true
			}
		}
		add("request ", e.Request)
		add("response ", e.Response)
	}
	return out, sc.Err()
}

type template struct {
	path string
	re   *regexp.Regexp
}

var param = regexp.MustCompile(`\\\{[^}]+\\\}`)

func pathTemplates(spec string) ([]template, error) {
	raw, err := cliout.ReadSelectedFile(spec)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Paths map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", spec, err)
	}
	var out []template
	for p := range doc.Paths {
		out = append(out, template{p, regexp.MustCompile("^" + param.ReplaceAllString(regexp.QuoteMeta(p), `[^/]+`) + "$")})
	}
	// The most literal template first, so a literal segment such as
	// /organizations/global isn't read as an organization's id.
	sort.Slice(out, func(i, j int) bool {
		ci, cj := strings.Count(out[i].path, "{"), strings.Count(out[j].path, "{")
		if ci != cj {
			return ci < cj
		}
		return out[i].path < out[j].path
	})
	return out, nil
}

func match(templates []template, path string) string {
	for _, t := range templates {
		if t.re.MatchString(path) {
			return t.path
		}
	}
	return ""
}
