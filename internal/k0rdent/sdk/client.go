// Package sdk provides typed operations over the pinned platform API.
//
// The SDK builds its own connection pool with the platform TLS policy and
// direct loopback connections. If [http.DefaultTransport] is a pointer to an
// [http.Transport], the SDK clones it. Otherwise the pool uses Go's default
// transport settings.
// Supply a transport using [k0rdent.WithTransport] or [k0rdent.WithBaseHTTPClient]
// to configure TLS and proxy settings.
package sdk

import (
	"context"
	"iter"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/kubeconfig"
)

// Client calls the platform using the generated request builders and a shared
// retry policy for reads. It is safe for simultaneous use by multiple goroutines.
type Client struct {
	wire   *k0rdent.Client
	policy RetryPolicy
}

// RetryPolicy sets the read retry budget and the read attempt deadline.
type RetryPolicy = behavior.RetryPolicy

// New constructs a client with the default read retry policy.
func New(endpoint string, options ...k0rdent.Option) (*Client, error) {
	return NewWithRetryPolicy(endpoint, behavior.DefaultRetryPolicy(), options...)
}

// NewWithRetryPolicy constructs a client with an explicit retry policy.
func NewWithRetryPolicy(endpoint string, policy RetryPolicy, options ...k0rdent.Option) (*Client, error) {
	wire, policy, err := behavior.Connect(endpoint, policy, options...)
	if err != nil {
		return nil, err
	}
	return &Client{wire: wire, policy: policy}, nil
}

func cursorValue(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

func (c *Client) noContent(ctx context.Context, method, operation string, send func(context.Context) (*http.Response, error), statuses ...int) error {
	response, err := behavior.Send(ctx, c.policy, method, operation, send)
	if err != nil {
		return err
	}
	return behavior.ExpectStatus(response, operation, statuses...)
}

// KubeconfigMetadataList selects entries from the metadata returned by ListKubeconfigs.
type KubeconfigMetadataList = kubeconfig.MetadataList

// ListKubeconfigs calls the listKubeconfigs operation and validates its required total.
func (c *Client) ListKubeconfigs(ctx context.Context, region, project, clusterID string, params *k0rdent.ListKubeconfigsParams, reqEditors ...k0rdent.RequestEditorFn) (k0rdent.KubeconfigPage, error) {
	page, err := c.readKubeconfigPage(ctx, region, project, clusterID, params, true, reqEditors...)
	if err != nil {
		return k0rdent.KubeconfigPage{}, err
	}
	return k0rdent.KubeconfigPage{Kubeconfigs: page.Kubeconfigs, NextPageToken: page.NextPageToken, Total: *page.Total}, nil
}

// AllKubeconfigs yields every kubeconfig under a cluster one at a time,
// starting from the cursor in params. A page may omit its total. A failed page
// ends the sequence with that error.
func (c *Client) AllKubeconfigs(ctx context.Context, region, project, clusterID string, params *k0rdent.ListKubeconfigsParams, reqEditors ...k0rdent.RequestEditorFn) iter.Seq2[k0rdent.Kubeconfig, error] {
	return kubeconfig.Items(ctx, params, 0, func(ctx context.Context, next *k0rdent.ListKubeconfigsParams) (kubeconfig.Page, error) {
		return c.readKubeconfigPage(ctx, region, project, clusterID, next, false, reqEditors...)
	})
}

func (c *Client) readKubeconfigPage(ctx context.Context, region, project, clusterID string, params *k0rdent.ListKubeconfigsParams, requireTotal bool, reqEditors ...k0rdent.RequestEditorFn) (kubeconfig.Page, error) {
	reader := kubeconfig.Reader{Wire: c.wire, Policy: c.policy}
	return reader.ListKubeconfigs(ctx, region, project, clusterID, params, requireTotal, reqEditors...)
}

// GetClusterKubeconfig returns the raw kubeconfig document for a cluster. It
// returns an error for a refused download, an empty body, an unexpected content
// type, or a plain-text body that is not a kubeconfig.
func (c *Client) GetClusterKubeconfig(ctx context.Context, region, project, clusterID string, reqEditors ...k0rdent.RequestEditorFn) ([]byte, error) {
	reader := kubeconfig.Reader{Wire: c.wire, Policy: c.policy}
	return reader.GetClusterKubeconfig(ctx, region, project, clusterID, reqEditors...)
}
