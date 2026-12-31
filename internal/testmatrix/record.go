package testmatrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var RecordEnv = provider.EnvVar("TEST_MATRIX_RECORD")

var TestEnv = provider.EnvVar("TEST_MATRIX_TEST")

var RejectPlannedPrivateTokenEnv = provider.EnvVar("TEST_REJECT_PLANNED_PRIVATE_TOKEN")

const UnknownTest = "unknown"

const (
	CellImport   = "import"
	CellUpdate   = "update"
	CellReplace  = "replace"
	CellFinished = "finished"
	CellSkipped  = "skipped"
)

type Line struct {
	Test     string `json:"test"`
	Resource string `json:"resource"`
	Path     string `json:"path"`
	Cell     string `json:"cell"`
	Why      string `json:"why,omitempty"`
}

func Skipped(file, test, why string) {
	keptMu.Lock()
	defer keptMu.Unlock()
	skips[file] = append(skips[file], Line{Test: test, Cell: CellSkipped, Why: why})
}

// Keep every optional interface the provider serves so recording preserves list resources and actions.
type server interface {
	tfprotov6.ProviderServer
	tfprotov6.ListResourceServer
	tfprotov6.ActionServer
}

func Wrap(s tfprotov6.ProviderServer, file, test, workspace string) (tfprotov6.ProviderServer, error) {
	r, err := wrap(s, file, test, false)
	if err != nil {
		return nil, err
	}
	if workspace != "" {
		r.dir += "\x00" + workspace
	}
	return r, nil
}

func wrap(s tfprotov6.ProviderServer, file, test string, toFile bool) (*recorder, error) {
	serverKey := fmt.Sprintf("%T", s)
	s = provider.WrapProtocolServer(s)
	full, ok := s.(server)
	if !ok {
		return nil, fmt.Errorf("the provider server %T doesn't serve list resources and actions, so the recorder can't wrap it", s)
	}
	if !filepath.IsAbs(file) {
		return nil, fmt.Errorf("the record file %q isn't an absolute path, so a binary run elsewhere would write somewhere else", file)
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	started := time.Now().UnixNano()
	return &recorder{
		server:    full,
		serverKey: serverKey,
		test:      test,
		file:      file,
		started:   started,
		dir:       dir,
		toFile:    toFile,
		instance:  fmt.Sprintf("%d-%d-%d", os.Getpid(), started, instances.Add(1)),
	}, nil
}

var instances atomic.Int64

func Serve(address string, newProvider func() fwprovider.Provider, file, test string, debug bool) error {
	if test == "" {
		test = UnknownTest
	}
	var opts []tf6server.ServeOpt
	if debug {
		opts = append(opts, tf6server.WithManagedDebug())
	}
	protocol := provider.WrapCLIProtocolServer(providerserver.NewProtocol6(newProvider())(), debug)
	s, err := wrap(protocol, file, test, true)
	if err != nil {
		return err
	}
	return tf6server.Serve(address, func() tfprotov6.ProviderServer { return s }, opts...)
}

// ServePlannedPrivateToken installs only the credential guard, without a
// matrix record. Narrowed, OpenTofu and real acceptance runs use this path.
func ServePlannedPrivateToken(address string, newProvider func() fwprovider.Provider, token string, debug bool) error {
	var opts []tf6server.ServeOpt
	if debug {
		opts = append(opts, tf6server.WithManagedDebug())
	}
	protocol := provider.WrapCLIProtocolServer(providerserver.NewProtocol6(newProvider())(), debug)
	s, err := WrapPlannedPrivateToken(protocol, token)
	if err != nil {
		return err
	}
	return tf6server.Serve(address, func() tfprotov6.ProviderServer { return s }, opts...)
}

type plannedPrivateTokenGuard struct {
	server
	token string
}

// WrapPlannedPrivateToken keeps the diagnostic redaction boundary, because
// this guard is the outermost server on its serve path.
func WrapPlannedPrivateToken(s tfprotov6.ProviderServer, token string) (tfprotov6.ProviderServer, error) {
	s = provider.WrapProtocolServer(s)
	full, ok := s.(server)
	if !ok {
		return nil, fmt.Errorf("the provider server %T doesn't serve list resources and actions, so the credential guard can't wrap it", s)
	}
	return &plannedPrivateTokenGuard{server: full, token: token}, nil
}

func (g *plannedPrivateTokenGuard) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	resp, err := g.server.PlanResourceChange(ctx, req)
	if err != nil || resp == nil {
		return resp, err
	}
	if privateErr := PlannedPrivateToken(resp, g.token); privateErr != nil {
		return resp, errors.Join(err, privateErr)
	}
	return resp, err
}

type recorder struct {
	server
	serverKey  string
	test, file string
	instance   string
	started    int64
	dir        string
	toFile     bool

	mu    sync.Mutex
	shape *shape
}

type shape struct {
	schemas    map[string]*tfprotov6.Schema
	identities map[string][]string
}

var shapes sync.Map

var recordMu sync.Mutex

func (r *recorder) object(ctx context.Context, typ string, st map[string]string) (object string, ok bool, err error) {
	names := r.identity(ctx, typ)
	if len(names) == 0 {
		return "", false, fmt.Errorf("%s has no identity schema, so the recorder can't tell its objects apart", typ)
	}
	parts := make([]string, 0, len(names))
	for _, n := range names {
		if st[n] == "<unknown>" {
			return "", false, nil
		}
		parts = append(parts, n+"="+st[n])
	}
	return strings.Join(parts, "\x00"), true, nil
}

func (r *recorder) note(ctx context.Context, typ string, st map[string]string, f fact, need bool) error {
	object, ok, err := r.object(ctx, typ, st)
	if err == nil && !ok && need {
		err = fmt.Errorf("can't tell which %s this is", typ)
	}
	if err != nil || !ok {
		return err
	}
	f.Instance, f.Started, f.Dir, f.Test, f.Resource, f.Object = r.instance, r.started, r.dir, r.test, typ, object
	if r.toFile {
		name := filepath.Join(filepath.Base(factsDir(r.file)), r.instance+".jsonl")
		return appendJSON(filepath.Dir(r.file), name, []any{f})
	}
	keptMu.Lock()
	defer keptMu.Unlock()
	kept[r.file] = append(kept[r.file], f)
	return nil
}

var (
	keptMu sync.Mutex
	kept   = map[string][]fact{}
	skips  = map[string][]Line{}
)

func appendJSON(directory, name string, values []any) error {
	if len(values) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, v := range values {
		if err := enc.Encode(v); err != nil {
			return err
		}
	}
	recordMu.Lock()
	defer recordMu.Unlock()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	if mkdirErr := root.MkdirAll(filepath.Dir(name), 0o700); mkdirErr != nil {
		return mkdirErr
	}
	f, err := root.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// One write, so lines from processes appending at once don't interleave.
	_, writeErr := f.Write(buf.Bytes())
	return errors.Join(writeErr, f.Close())
}

func openFacts(file string) (*os.Root, error) {
	root, err := os.OpenRoot(filepath.Dir(file))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.OpenRoot(filepath.Base(factsDir(file)))
}

func failed[T any](resp T, err, recordErr error) (T, error) {
	if recordErr != nil {
		return resp, errors.Join(err, fmt.Errorf("testing matrix recorder: %w", recordErr))
	}
	return resp, err
}

func (r *recorder) load(ctx context.Context) *shape {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shape != nil {
		return r.shape
	}
	key := r.serverKey
	if s, ok := shapes.Load(key); ok {
		if s, ok := s.(*shape); ok {
			r.shape = s
			return s
		}
	}
	resp, err := r.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil || resp == nil {
		return &shape{}
	}
	ids, err := r.GetResourceIdentitySchemas(ctx, &tfprotov6.GetResourceIdentitySchemasRequest{})
	if err != nil || ids == nil {
		return &shape{}
	}
	s := &shape{schemas: resp.ResourceSchemas, identities: map[string][]string{}}
	for typ, is := range ids.IdentitySchemas {
		for _, a := range is.IdentityAttributes {
			s.identities[typ] = append(s.identities[typ], a.Name)
		}
		sort.Strings(s.identities[typ])
	}
	shapes.Store(key, s)
	r.shape = s
	return s
}

func (r *recorder) schema(ctx context.Context, typ string) *tfprotov6.Schema {
	return r.load(ctx).schemas[typ]
}

func (r *recorder) identity(ctx context.Context, typ string) []string {
	return r.load(ctx).identities[typ]
}

func (r *recorder) decode(ctx context.Context, typ string, v *tfprotov6.DynamicValue) (map[string]string, bool) {
	s := r.schema(ctx, typ)
	if s == nil || v == nil {
		return nil, false
	}
	val, err := v.Unmarshal(s.ValueType())
	if err != nil || val.IsNull() {
		return nil, false
	}
	return Flatten(val), true
}

func Flatten(v tftypes.Value) map[string]string {
	found := flattenedLeaves{}
	found.walk(v, "")
	out := make(map[string]string, len(found))
	for path, values := range found {
		slices.Sort(values)
		out[path] = strings.Join(values, "\x00")
	}
	return out
}

type flattenedLeaves map[string][]string

func (f flattenedLeaves) walk(value tftypes.Value, prefix string) []string {
	if value.IsNull() {
		return nil
	}
	if !value.IsKnown() {
		return []string{"<unknown>"}
	}
	typ := value.Type()
	switch {
	case typ.Is(tftypes.Object{}):
		return f.keyed(value, prefix, true)
	case typ.Is(tftypes.Map{}):
		return f.keyed(value, prefix, false)
	case typ.Is(tftypes.List{}), typ.Is(tftypes.Set{}), typ.Is(tftypes.Tuple{}):
		return f.elements(value, prefix, typ.Is(tftypes.List{}))
	default:
		return []string{value.String()}
	}
}

func (f flattenedLeaves) keyed(value tftypes.Value, prefix string, object bool) []string {
	var entries map[string]tftypes.Value
	if err := value.As(&entries); err != nil {
		return []string{"<" + err.Error() + ">"}
	}
	var out []string
	for key, child := range entries {
		if object {
			out = f.objectChild(out, prefix, key, child)
		} else {
			out = append(out, key+":"+f.join(child, prefix))
		}
	}
	return out
}

func (f flattenedLeaves) objectChild(out []string, prefix, key string, value tftypes.Value) []string {
	if value.IsNull() {
		return out
	}
	path := prefix + key
	leaves := f.walk(value, path+".")
	slices.Sort(leaves)
	f[path] = append(f[path], strings.Join(leaves, "\x01"))
	for _, leaf := range leaves {
		out = append(out, key+"="+leaf)
	}
	return out
}

func (f flattenedLeaves) elements(value tftypes.Value, prefix string, ordered bool) []string {
	var elements []tftypes.Value
	if err := value.As(&elements); err != nil {
		return []string{"<" + err.Error() + ">"}
	}
	var out []string
	for index, child := range elements {
		element := f.join(child, prefix)
		if ordered {
			element = fmt.Sprint(index) + ":" + element
		}
		out = append(out, element)
	}
	return out
}

func (f flattenedLeaves) join(value tftypes.Value, prefix string) string {
	leaves := f.walk(value, prefix)
	slices.Sort(leaves)
	return strings.Join(leaves, "\x01")
}

func (r *recorder) ImportResourceState(ctx context.Context, req *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error) {
	resp, err := r.server.ImportResourceState(ctx, req)
	if err != nil || resp == nil {
		return resp, err
	}
	var recordErr error
	for _, ir := range resp.ImportedResources {
		if st, ok := r.decode(ctx, ir.TypeName, ir.State); ok {
			recordErr = errors.Join(recordErr, r.note(ctx, ir.TypeName, st, fact{Import: true}, true))
		}
	}
	return failed(resp, err, recordErr)
}

func (r *recorder) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	resp, err := r.server.ReadResource(ctx, req)
	if err != nil || resp == nil {
		return resp, err
	}
	if st, ok := r.decode(ctx, req.TypeName, req.CurrentState); ok {
		return failed(resp, err, r.note(ctx, req.TypeName, st, fact{Read: true}, false))
	}
	return resp, err
}

func (r *recorder) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	resp, err := r.server.ApplyResourceChange(ctx, req)
	if err != nil || resp == nil {
		return resp, err
	}
	if st, ok := r.decode(ctx, req.TypeName, resp.NewState); ok {
		if prior, decoded := r.decode(ctx, req.TypeName, req.PriorState); decoded && maps.Equal(st, prior) {
			for _, d := range resp.Diagnostics {
				if d.Severity == tfprotov6.DiagnosticSeverityError {
					return resp, err
				}
			}
		}
		config, _ := r.decode(ctx, req.TypeName, req.Config)
		return failed(resp, err, r.note(ctx, req.TypeName, st, fact{Config: config, Applied: true}, false))
	}
	return resp, err
}

func (r *recorder) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	resp, err := r.server.PlanResourceChange(ctx, req)
	if err != nil || resp == nil {
		return resp, err
	}
	if token := os.Getenv(RejectPlannedPrivateTokenEnv); token != "" {
		if privateErr := PlannedPrivateToken(resp, token); privateErr != nil {
			return failed(resp, err, privateErr)
		}
	}
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			return resp, err
		}
	}
	prior, hasPrior := r.decode(ctx, req.TypeName, req.PriorState)
	config, _ := r.decode(ctx, req.TypeName, req.Config)
	planned, isPlanned := r.decode(ctx, req.TypeName, resp.PlannedState)
	if !isPlanned {
		return resp, err
	}
	if !hasPrior {
		return failed(resp, err, r.note(ctx, req.TypeName, planned, fact{Config: config}, false))
	}
	f := existingObjectPlan(prior, planned, config, writeOnlyPaths(r.schema(ctx, req.TypeName)), resp.RequiresReplace)
	return failed(resp, err, r.note(ctx, req.TypeName, prior, f, true))
}

func PlannedPrivateToken(response *tfprotov6.PlanResourceChangeResponse, token string) error {
	if token == "" || len(response.PlannedPrivate) == 0 {
		return nil
	}
	var private map[string][]byte
	if err := json.Unmarshal(response.PlannedPrivate, &private); err != nil {
		return fmt.Errorf("decoding planned provider-private values: %w", err)
	}
	for _, value := range private {
		if bytes.Contains(value, []byte(token)) {
			return fmt.Errorf("the create token reached planned provider-private data before apply")
		}
	}
	return nil
}

func writeOnlyPaths(schema *tfprotov6.Schema) map[string]bool {
	paths := map[string]bool{}
	if schema == nil || schema.Block == nil {
		return paths
	}
	for _, attr := range schema.Block.Attributes {
		paths[attr.Name] = attr.WriteOnly
	}
	return paths
}

// Terraform applies a write-only value only alongside a change it stores.
func existingObjectPlan(prior, planned, config map[string]string, writeOnly map[string]bool, requiresReplace []*tftypes.AttributePath) fact {
	f := fact{Config: config, Prior: true}
	for _, path := range requiresReplace {
		f.Replaces = append(f.Replaces, attrPathString(path))
	}
	stateChanged := func(path string) bool { return planned[path] != prior[path] }
	f.Moved = appendMatchingPaths(nil, prior, planned, stateChanged)
	f.Replacing = slices.ContainsFunc(f.Moved, func(path string) bool { return coveredBy(path, f.Replaces) })
	if f.Replacing {
		return f
	}
	f.Imported = appendMatchingPaths(nil, prior, config, func(path string) bool {
		return writeOnly[path] && config[path] != "" || !stateChanged(path)
	})
	if len(f.Moved) > 0 {
		f.Moved = appendMatchingPaths(f.Moved, config, nil, func(path string) bool { return writeOnly[path] })
	}
	return f
}

func appendMatchingPaths(paths []string, first, second map[string]string, keep func(string) bool) []string {
	for path := range first {
		if keep(path) {
			paths = append(paths, path)
		}
	}
	for path := range second {
		if _, present := first[path]; !present && keep(path) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

func attrPathString(p *tftypes.AttributePath) string {
	var names []string
	for _, s := range p.Steps() {
		if n, ok := s.(tftypes.AttributeName); ok {
			names = append(names, string(n))
		}
	}
	return strings.Join(names, ".")
}

func coveredBy(path string, replaced []string) bool {
	for _, r := range replaced {
		if path == r || strings.HasPrefix(path, r+".") {
			return true
		}
	}
	return false
}
