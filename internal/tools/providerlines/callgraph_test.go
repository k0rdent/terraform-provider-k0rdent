package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderReachabilityUsesTypedLifecycleRoots(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	files := providerGraphFixture()
	copyGraphDependencies(t, repo)
	for name, source := range files {
		writeGraphFixture(t, repo, name, source)
	}
	bodies, err := providerReachability(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	const providerFile = "internal/provider/objects.go"
	const helperFile = "internal/provider/helper/helper.go"
	const siblingFile = "internal/sibling/hook.go"
	const sdkFile = "internal/k0rdent/callback.go"
	for prefix, owners := range map[string]shares{
		"func newResource":         {1, 0, 0},
		"func guarded":             {},
		"func shared":              {1.0 / 3, 1.0 / 3, 0},
		"func(_ int) { h.Nested()": {1, 0, 0},
	} {
		checkGraphBody(t, files[providerFile], bodies[providerFile], prefix, owners)
	}
	for _, prefix := range []string{"func (Engine) Execute", "func Deliver", "func InitTarget", "func Apply[", "func Callback", "func Nested", "func MetaHook"} {
		checkGraphBody(t, files[helperFile], bodies[helperFile], prefix, shares{1, 0, 0})
	}
	for _, prefix := range []string{
		"func (Handler) ServeHTTP", "func (Writer) Write", "func (GlobalWriter) Write", "func (LocalWriter) Write",
		"func (Listener) Accept", "func (Connection) Read",
	} {
		checkGraphBody(t, files[helperFile], bodies[helperFile], prefix, shares{1})
	}
	checkGraphBody(t, files[siblingFile], bodies[siblingFile], "func CrossPackage", shares{1})
	checkGraphBody(t, files[sdkFile], bodies[sdkFile], "func Run", shares{1})
	summary, err := measureRepository(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	checkModuleCensus(t, summary, siblingFile, sdkFile)
	for _, prefix := range []string{"func (Unused) Execute", "func Wrong", "func (Hidden) Invisible", "func (Writer) Unexposed"} {
		if _, ok := findGraphBody(files[helperFile], bodies[helperFile], prefix); ok {
			t.Errorf("unreachable %s unexpectedly classified", prefix)
		}
	}
	// Same-line closures get their own physical spans even if their parent
	// declaration has a different span on that line.
	source := files[providerFile]
	literal, found := findGraphBody(source, bodies[providerFile], "func(_ int) { h.Nested()")
	if want := "func(_ int) { h.Nested() }"; !found || source[literal.start:literal.end] != want {
		t.Errorf("literal span = %+v, found %v, want %q", literal, found, want)
	}
}

func checkModuleCensus(t *testing.T, summary report, siblingFile, sdkFile string) {
	t.Helper()
	files := make(map[string]sourceFile)
	for _, file := range summary.Files {
		files[file.Path] = file
	}
	if got := files[siblingFile]; got.RawCRUD != 3 || got.WeightedCRUD != 3 {
		t.Errorf("same-module helper has raw %d and weighted %v, want three provider syntax units", got.RawCRUD, got.WeightedCRUD)
	}
	if got := files[sdkFile]; got.RawCRUD != 0 || got.WeightedCRUD != 0 || summary.SDKClientLines != got.Code || got.Code == 0 {
		t.Errorf("SDK helper has %d code, %d raw and %v weighted provider lines, SDK census %d", got.Code, got.RawCRUD, got.WeightedCRUD, summary.SDKClientLines)
	}
}

func providerGraphFixture() map[string]string {
	return map[string]string{
		"internal/provider/objects.go": `package provider
import (
 "context"
 "io"
 "net/http"
 "reflect"
 "runtime"
 h "provider.test/internal/provider/helper"
 "github.com/hashicorp/terraform-plugin-framework/datasource"
 "github.com/hashicorp/terraform-plugin-framework/provider"
 "github.com/hashicorp/terraform-plugin-framework/resource"
)
var _ provider.Provider = providerObject{}
var _ datasource.DataSource = data{}
var initCall func()
var globalWriter io.Writer
func init() { initCall = h.InitTarget }
type providerObject struct{}
func (providerObject) Resources(context.Context) []func() resource.Resource { return []func() resource.Resource{newResource} }
func (providerObject) DataSources(context.Context) []func() datasource.DataSource { return nil }
func (providerObject) Metadata(context.Context, provider.MetadataRequest, *provider.MetadataResponse) {}
func (providerObject) Schema(context.Context, provider.SchemaRequest, *provider.SchemaResponse) {}
func (providerObject) Configure(context.Context, provider.ConfigureRequest, *provider.ConfigureResponse) {}
func newResource() resource.Resource { return thing{} }
type sharedMeta[T any] struct{}
func (sharedMeta[T]) Metadata(context.Context, resource.MetadataRequest, *resource.MetadataResponse) { h.MetaHook() }
type thing struct{ sharedMeta[int] }
func (thing) Create(context.Context, resource.CreateRequest, *resource.CreateResponse) {
 var executor h.Executor = h.Engine{}
 h.Dispatch(executor)
 go h.Deliver()
 initCall()
 h.Apply(h.Callback, 3)
 shared()
 http.Handle("/fixture", h.Handler{})
 exposeWriter(makeWriter())
 globalWriter = h.GlobalWriter{}
 exposeWriter(globalWriter)
 var localWriter io.Writer = h.LocalWriter{}
 runtime.KeepAlive(&localWriter)
 exposeWriter(localWriter)
 new(http.Server).Serve(h.Listener{})
 if method := reflect.ValueOf(h.Hidden{}).MethodByName("Invisible"); method.IsValid() { method.Call(nil) }
}
func makeWriter() io.Writer { return h.Writer{} }
func exposeWriter(w io.Writer) { io.WriteString(w, "callback") }
func (thing) Read(context.Context, resource.ReadRequest, *resource.ReadResponse) { h.Apply(func(_ int) { h.Nested() }, 5) }
func (thing) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {}
func (thing) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {}
func (thing) Schema(context.Context, resource.SchemaRequest, *resource.SchemaResponse) {}
func (thing) ModifyPlan(context.Context, resource.ModifyPlanRequest, *resource.ModifyPlanResponse) { shared(); guarded() }
type data struct{}
func (data) Read(context.Context, datasource.ReadRequest, *datasource.ReadResponse) { shared() }
func (data) Schema(context.Context, datasource.SchemaRequest, *datasource.SchemaResponse) {}
func (data) Metadata(context.Context, datasource.MetadataRequest, *datasource.MetadataResponse) {}
type impostor struct{}
func (impostor) Create() { h.Wrong() }
func shared() {}
func guarded() {}
`,
		"internal/provider/helper/helper.go": `package helper
import (
 "net"
 "net/http"
 "provider.test/internal/k0rdent"
)
type Executor interface { Execute() }
type Engine struct{}
func (Engine) Execute() { k0rdent.Run() }
type Unused struct{}
func (Unused) Execute() {}
func Dispatch(executor Executor) { executor.Execute() }
type Hidden struct{}
func (Hidden) Invisible() {}
func Deliver() {}
func InitTarget() {}
func Wrong() {}
func Apply[T any](callback func(T), item T) { callback(item) }
func Callback(int) {}
func Nested() {}
func MetaHook() {}
type Handler struct{}
func (Handler) ServeHTTP(http.ResponseWriter, *http.Request) {}
type Writer struct{}
func (Writer) Write(p []byte) (int, error) { return len(p), nil }
func (Writer) Unexposed() {}
type GlobalWriter struct{}
func (GlobalWriter) Write(p []byte) (int, error) { return len(p), nil }
type LocalWriter struct{}
func (LocalWriter) Write(p []byte) (int, error) { return len(p), nil }
type Listener struct { net.Listener }
func (Listener) Accept() (net.Conn, error) { return Connection{}, nil }
type Connection struct { net.Conn }
func (Connection) Read(p []byte) (int, error) { return len(p), nil }
`,
		"internal/k0rdent/callback.go": `package k0rdent
import "provider.test/internal/sibling"
func Run() { sibling.CrossPackage() }
`,
		"internal/sibling/hook.go": `package sibling
func CrossPackage() { println("cross-package helper") }
`,
	}
}

func copyGraphDependencies(t *testing.T, repo string) {
	t.Helper()
	writeGraphFixture(t, repo, releaseManifest, graphFixtureRelease)
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join("../../..", name))
		if err != nil {
			t.Fatal(err)
		}
		source := string(data)
		if name == "go.mod" {
			_, requirements, _ := strings.Cut(source, "\n")
			source = "module provider.test\n" + requirements
		}
		writeGraphFixture(t, repo, name, source)
	}
}

const graphFixtureRelease = `builds:
  - env: [CGO_ENABLED=0]
    goos: [linux]
    goarch: [amd64]
`

func writeGraphFixture(t *testing.T, repo, name, source string) {
	t.Helper()
	file := filepath.Join(repo, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkGraphBody(t *testing.T, source string, bodies []reachableBody, prefix string, owners shares) {
	t.Helper()
	body, found := findGraphBody(source, bodies, prefix)
	if !found || body.owners != owners {
		t.Errorf("%s has owner shares %v (found %v), want %v", prefix, body.owners, found, owners)
	}
}

func findGraphBody(source string, bodies []reachableBody, prefix string) (reachableBody, bool) {
	for _, body := range bodies {
		if strings.HasPrefix(source[body.start:body.end], prefix) {
			return body, true
		}
	}
	return reachableBody{}, false
}
