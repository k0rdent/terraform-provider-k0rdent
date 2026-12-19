package provider

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dunglas/httpsfv"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type platformDeprecationKey struct{}

// The protocol server shares these notices across calls in a provider run,
// including requests made by the kubeconfig relay between RPCs.
type platformDeprecations struct {
	mu      sync.Mutex
	pending map[string]platformNotice
	warned  map[string]struct{}
}

type platformNotice struct {
	deprecation string
	sunset      string
}

func (d *platformDeprecations) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, platformDeprecationKey{}, d)
}

func observePlatformDeprecation(req *http.Request, resp *http.Response) {
	if resp == nil {
		return
	}
	operation, _ := k0rdent.OperationIDFromContext(req.Context())
	notices, ok := req.Context().Value(platformDeprecationKey{}).(*platformDeprecations)
	if operation == "" || !ok || notices == nil {
		return
	}
	deprecation := deprecationDate(resp.Header.Values("Deprecation"))
	sunset := noticeDate(http.ParseTime(resp.Header.Get("Sunset")))
	if deprecation == "" && sunset == "" {
		return
	}
	notices.add(operation, platformNotice{deprecation: deprecation, sunset: sunset})
}

func (d *platformDeprecations) add(operation string, notice platformNotice) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, alreadyWarned := d.warned[operation]; alreadyWarned {
		return
	}
	if d.pending == nil {
		d.pending = make(map[string]platformNotice)
	}
	prev := d.pending[operation]
	d.pending[operation] = platformNotice{
		deprecation: cmp.Or(prev.deprecation, notice.deprecation),
		sunset:      cmp.Or(prev.sunset, notice.sunset),
	}
}

func (d *platformDeprecations) warnings() []*tfprotov6.Diagnostic {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pending) == 0 {
		return nil
	}
	if d.warned == nil {
		d.warned = make(map[string]struct{}, len(d.pending))
	}
	var out []*tfprotov6.Diagnostic
	for _, op := range slices.Sorted(maps.Keys(d.pending)) {
		d.warned[op] = struct{}{}
		out = append(out, d.pending[op].diagnostic(op))
	}
	d.pending = nil
	return out
}

func (n platformNotice) diagnostic(operation string) *tfprotov6.Diagnostic {
	var detail []string
	if n.deprecation != "" {
		detail = append(detail, "Deprecation date "+n.deprecation)
	}
	if n.sunset != "" {
		detail = append(detail, "Sunset date "+n.sunset)
	}
	return &tfprotov6.Diagnostic{
		Severity: tfprotov6.DiagnosticSeverityWarning,
		Summary:  "Platform published a deprecation notice for " + operation,
		Detail:   strings.Join(detail, "\n"),
	}
}

func deprecationDate(fields []string) string {
	if len(fields) == 0 {
		return ""
	}
	// RFC 9651 combines field lines before parsing. A list of Dates is
	// invalid for the Item specified by RFC 9745.
	item, err := httpsfv.UnmarshalItem(fields)
	if err != nil {
		return ""
	}
	date, ok := item.Value.(time.Time)
	if !ok {
		return ""
	}
	return date.UTC().Format(time.RFC3339)
}

func noticeDate(date time.Time, err error) string {
	if err != nil {
		return ""
	}
	return date.UTC().Format(time.RFC3339)
}
