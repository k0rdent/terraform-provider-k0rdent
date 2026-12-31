package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

type walkthroughDestroyReceipts struct {
	mu     sync.Mutex
	byPath map[string]realapi.SweepObject
}

func (r *walkthroughDestroyReceipts) remember(collection *url.URL, made realapi.SweepObject) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byPath[strings.TrimRight(collection.EscapedPath(), "/")+"/"+url.PathEscape(made.ID)] = made
}

func walkthroughCreateResponse(resp *http.Response) *http.Response {
	endpoint, err := url.Parse(os.Getenv(provider.EnvVar("ENDPOINT")))
	if err != nil || endpoint.Path == "" || endpoint.Path == "/" {
		return resp
	}
	record := *resp
	record.Request = resp.Request.Clone(resp.Request.Context())
	record.Request.URL.Path = strings.TrimPrefix(record.Request.URL.Path, strings.TrimRight(endpoint.Path, "/"))
	record.Request.URL.RawPath = strings.TrimPrefix(resp.Request.URL.EscapedPath(), strings.TrimRight(endpoint.EscapedPath(), "/"))
	return &record
}

func (w walkthroughDir) tryCleanupDestroy(landscape string) ([]byte, error) {
	w.t.Helper()
	if landscape != landscapeHardware {
		return w.try("destroy", "-auto-approve", "-input=false")
	}
	base := os.Getenv(provider.EnvVar("ENDPOINT"))
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.Host == "" {
		return nil, fmt.Errorf("hardware cleanup needs the API endpoint")
	}
	recorder := newPipelineRecorderWithGuard(w.t, base, func(req *http.Request) error {
		return w.destroyReceipts.check(req, endpoint)
	})
	out, err := w.withRecorder(recorder).try("destroy", "-auto-approve", "-input=false")
	if err != nil {
		return out, err
	}
	return out, w.destroyReceipts.verifyGone(context.WithoutCancel(w.t.Context()))
}

func (r *walkthroughDestroyReceipts) verifyGone(ctx context.Context) error {
	made := r.made()
	if len(made) == 0 {
		return nil
	}
	meta, err := sweepMeta(ctx)
	if err != nil {
		return fmt.Errorf("could not check the hardware cleanup: %w", err)
	}
	check := sweepRun{made: made, meta: meta}
	if err := check.verifyMade(ctx); err != nil {
		return fmt.Errorf("hardware cleanup could not confirm deletion: %w", err)
	}
	return nil
}

func (r *walkthroughDestroyReceipts) made() map[realapi.SweepObject]bool {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	made := make(map[realapi.SweepObject]bool, len(r.byPath))
	for _, o := range r.byPath {
		made[o] = true
	}
	return made
}

func (r *walkthroughDestroyReceipts) check(req *http.Request, endpoint *url.URL) error {
	write := req.Clone(req.Context())
	(&httputil.ProxyRequest{In: req, Out: write}).SetURL(endpoint)
	target := *write.URL
	if write.Method == http.MethodPost {
		target.Path = strings.TrimSuffix(target.Path, "/cancel")
		target.RawPath = strings.TrimSuffix(target.RawPath, "/cancel")
	}
	target.RawQuery = ""
	path := target.EscapedPath()
	apiPath := strings.TrimPrefix(path, strings.TrimRight(endpoint.EscapedPath(), "/"))
	row, ok := readCleanupIdentity(write, &target)
	if !ok {
		return fmt.Errorf("refusing cleanup at %s: could not verify its UID", apiPath)
	}
	expected := r.uidAt(path)
	if expected == "" {
		if r.permitsVPCReset(write, &target, apiPath, row) {
			return nil
		}
		return fmt.Errorf("refusing cleanup at %s: found UID %q, and no create response recorded its UID. Check the platform's create records to confirm what this run made before removing the object", apiPath, row.UID)
	}
	if !strings.EqualFold(row.UID, expected) {
		return fmt.Errorf("refusing cleanup at %s: found UID %q, and the platform answered the create with %q. With the release run's sweep list, run make sweep SWEEP_REGION=\"$K0RDENT_REGION\" SWEEP_CONFIRM=%q", apiPath, row.UID, expected, endpoint.Host)
	}
	return nil
}

func (r *walkthroughDestroyReceipts) uidAt(path string) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byPath[path].UID
}

// A VPC binding belongs to the cluster or instance group that made the VPC.
// The platform reports that owner's UID even though there is no VPC create.
func (r *walkthroughDestroyReceipts) permitsVPCReset(write *http.Request, target *url.URL, apiPath string, row cleanupIdentity) bool {
	if r == nil {
		return false
	}
	parts := strings.Split(apiPath, "/")
	if write.Method != http.MethodPost || write.URL.EscapedPath() != target.EscapedPath() ||
		len(parts) != 9 || parts[1] != "v1" || parts[2] != "regions" || parts[4] != "projects" ||
		parts[6] != "networking" || parts[7] != "vpcs" {
		return false
	}
	if url.PathEscape(row.ID) != parts[8] || !realapi.ValidSweepUID(row.OwnerID) {
		return false
	}
	var collection string
	switch row.OwnerKind {
	case "cluster":
		collection = "clusters"
	case "instance_group":
		collection = "instance-groups"
	default:
		return false
	}
	prefix := strings.TrimSuffix(target.EscapedPath(), "/networking/vpcs/"+parts[8]) + "/compute/" + collection + "/"
	r.mu.Lock()
	defer r.mu.Unlock()
	for path, made := range r.byPath {
		if strings.HasPrefix(path, prefix) && strings.EqualFold(made.UID, row.OwnerID) {
			return true
		}
	}
	return false
}

type cleanupIdentity struct{ ID, UID, OwnerKind, OwnerID string }

var cleanupIdentityTransport = provider.NewPlatformTransport()

func readCleanupIdentity(write *http.Request, target *url.URL) (cleanupIdentity, bool) {
	ctx, cancel := context.WithTimeout(write.Context(), harnessCallLimit)
	defer cancel()
	read := write.Clone(ctx)
	read.Method, read.URL = http.MethodGet, target
	read.Body, read.ContentLength, read.GetBody = nil, 0, nil
	read.Header = http.Header{"Authorization": write.Header.Values("Authorization")}
	resp, err := cleanupIdentityTransport.RoundTrip(read)
	if err != nil {
		return cleanupIdentity{}, false
	}
	defer resp.Body.Close()
	var row cleanupIdentity
	ok := resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&row) == nil
	return row, ok
}
