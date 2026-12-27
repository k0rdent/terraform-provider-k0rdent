package realapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

type scopePermission struct {
	Action       string `json:"action"`
	Resource     string `json:"resource"`
	ResourceType string `json:"resourceType"`
	ParentOrg    string `json:"parentOrg,omitempty"`
}

type scopePermissionRequest struct {
	Token  string            `json:"token"`
	Checks []scopePermission `json:"checks"`
}

type scopePermissionResult struct {
	Allowed *bool `json:"allowed"`
}

func checkScopeProjectPermissions(ctx context.Context, endpoint, token, org string) error {
	checks := []scopePermission{
		{Action: "org.projects.create", Resource: org, ResourceType: "org"},
		{Action: "org.projects.delete", Resource: org, ResourceType: "org"},
		{Action: "compute.resources.read", Resource: "acc-token-scope-permission-check", ResourceType: "project", ParentOrg: org},
	}
	results, err := postScopePermissionCheck(ctx, endpoint, scopePermissionRequest{Token: token, Checks: checks})
	if err != nil {
		return err
	}
	if len(results) != len(checks) {
		return errors.New("permission self-check returned invalid results")
	}
	var denied []string
	for i, result := range results {
		if result.Allowed == nil {
			return errors.New("permission self-check result is missing allowed")
		}
		if !*result.Allowed {
			denied = append(denied, checks[i].Action)
		}
	}
	if len(denied) != 0 {
		return fmt.Errorf("missing permissions in organization %s: %s", org, strings.Join(denied, ", "))
	}
	return nil
}

func postScopePermissionCheck(ctx context.Context, endpoint string, body scopePermissionRequest) ([]scopePermissionResult, error) {
	address, err := url.JoinPath(endpoint, "/v1/regions/global/auth/check")
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+body.Token)
	pool := provider.NewPlatformTransport()
	defer pool.CloseIdleConnections()
	client := &http.Client{
		Transport: k0rdent.NewCredentialTransport(pool),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("permission self-check returned HTTP %d", response.StatusCode)
	}
	var result struct {
		Results []scopePermissionResult `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode permission self-check: %w", err)
	}
	return result.Results, nil
}
