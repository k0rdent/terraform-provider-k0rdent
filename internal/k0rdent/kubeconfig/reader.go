package kubeconfig

import (
	"context"
	"errors"
	"iter"
	"mime"
	"net/http"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// ErrPageLimit ends a walk at the caller's page limit, and errors.Is reports it.
var ErrPageLimit = errors.New("the kubeconfig list exceeded its page limit")

const (
	listOperation     = "listKubeconfigs"
	downloadOperation = "getClusterKubeconfig"

	// MaxDownloadBytes bounds each kubeconfig download at one MiB.
	// A typical kubeconfig is tens of kilobytes, leaving headroom under that limit.
	MaxDownloadBytes = 1 << 20
)

var kubeconfigLinks = [...]k0rdent.OperationRoute{
	k0rdent.Operations[downloadOperation].Route(),
	(k0rdent.OperationInfo{Path: k0rdent.Operations[listOperation].Path + "/{id}"}).Route(),
	(k0rdent.OperationInfo{Path: k0rdent.Operations[listOperation].Path + "/{id}/download"}).Route(),
}

// Reader reads kubeconfig metadata and downloads through a generated wire
// client, applying Policy to every attempt.
type Reader struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// ListKubeconfigs reads one page and refuses a self link that names another
// cluster, project, or region. A reply without a total is refused when
// requireTotal is set.
func (r Reader) ListKubeconfigs(ctx context.Context, region, project, clusterID string, params *k0rdent.ListKubeconfigsParams, requireTotal bool, edits ...k0rdent.RequestEditorFn) (Page, error) {
	answer, err := behavior.Send(ctx, r.Policy, http.MethodGet, listOperation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.ListKubeconfigs(ctx, region, project, clusterID, params, edits...) //nolint:staticcheck // The credential download does not return this metadata.
	})
	if err != nil {
		return Page{}, err
	}
	page, err := behavior.Decode[Page](answer, listOperation, http.StatusOK)
	if err != nil {
		return Page{}, err
	}
	if requireTotal && page.Total == nil {
		return Page{}, listFailure(answer, "kubeconfig page requires a nonnegative total")
	}
	for _, row := range page.Kubeconfigs {
		if row.SelfLink != nil && kubeconfigLinkLeavesScope(*row.SelfLink, region, project, clusterID) {
			return Page{}, listFailure(answer, "response identifies a kubeconfig for a different cluster, project, or region")
		}
	}
	return page, nil
}

func kubeconfigLinkLeavesScope(link, region, project, clusterID string) bool {
	for _, route := range kubeconfigLinks {
		if scope, known := route.Params(link); known {
			return scope["region"] != region || scope["project"] != project || scope["clusterId"] != clusterID
		}
	}
	return false
}

func listFailure(answer behavior.Response, message string) *k0rdent.APIError {
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, nil, listOperation)
	failure.Message = message
	return failure
}

// GetClusterKubeconfig downloads one cluster's kubeconfig, reading at most one
// MiB. An empty body, an unexpected content type, or a plain-text body that is
// not a kubeconfig is refused.
func (r Reader) GetClusterKubeconfig(ctx context.Context, region, project, clusterID string, edits ...k0rdent.RequestEditorFn) ([]byte, error) {
	answer, err := behavior.SendWithBodyLimit(ctx, r.Policy, http.MethodGet, downloadOperation, MaxDownloadBytes, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.GetClusterKubeconfig(ctx, region, project, clusterID, edits...)
	})
	if err != nil {
		return nil, err
	}
	mediaType, _, parseErr := mime.ParseMediaType(answer.HTTP.Header.Get("Content-Type"))
	accepted := []string{"application/octet-stream", "application/yaml", "application/x-yaml", "text/yaml", "text/x-yaml", "text/plain"}
	var problem string
	switch {
	case answer.HTTP.StatusCode != http.StatusOK:
		problem = "expected HTTP 200 for the kubeconfig download"
	case len(answer.Body) == 0:
		problem = "the kubeconfig download was empty"
	case parseErr != nil || !slices.Contains(accepted, mediaType):
		problem = "the kubeconfig response has an unexpected content type"
	case mediaType == "text/plain" && !isKubeconfigDocument(answer.Body):
		problem = "the plain-text response isn't a kubeconfig document"
	default:
		return answer.Body, nil
	}
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, nil, downloadOperation)
	failure.Message = problem
	return nil, failure
}

func isKubeconfigDocument(body []byte) bool {
	var document struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
	}
	return yaml.Unmarshal(body, &document) == nil && document.APIVersion == "v1" && document.Kind == "Config"
}

// PageReader reads one page of kubeconfig metadata with the caller's paging
// parameters.
type PageReader func(context.Context, *k0rdent.ListKubeconfigsParams) (Page, error)

// ReadCatalog walks the pages through the reader and returns every row, stopping
// at the first error.
func (read PageReader) ReadCatalog(ctx context.Context, pageSize, maxPages int) (MetadataList, error) {
	params := &k0rdent.ListKubeconfigsParams{PageSize: &pageSize}
	return behavior.CollectItems(Items(ctx, params, maxPages, read))
}

// Items follows the cursor and checks the reported total. A zero page budget uses the shared default.
func Items(ctx context.Context, params *k0rdent.ListKubeconfigsParams, maxPages int,
	fetch func(context.Context, *k0rdent.ListKubeconfigsParams) (Page, error)) iter.Seq2[k0rdent.Kubeconfig, error] {
	var query k0rdent.ListKubeconfigsParams
	if params != nil {
		query = *params
	}
	var start string
	if query.PageToken != nil {
		start = *query.PageToken
	}
	sharedBudget := behavior.PageBudgetForLocalLimit(maxPages)
	return func(yield func(k0rdent.Kubeconfig, error) bool) {
		pages := 0
		type cursorPage = behavior.Page[k0rdent.Kubeconfig]
		behavior.CursorItemsWithTotalAndBudget(ctx, start, sharedBudget, func(ctx context.Context, cursor string) (cursorPage, error) {
			if maxPages > 0 && pages == maxPages {
				return cursorPage{}, ErrPageLimit
			}
			pages++
			next := query
			if cursor != start || query.PageToken != nil {
				next.PageToken = &cursor
			}
			page, err := fetch(ctx, &next)
			return cursorPage{Items: page.Kubeconfigs, NextToken: page.NextPageToken, Total: page.Total}, err
		})(yield)
	}
}
