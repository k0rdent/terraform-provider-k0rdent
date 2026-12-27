// Package project implements the shared project operations.
package project

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const getProjectOperation = "getProjectInOrg"

var projectRoute = k0rdent.Operations[getProjectOperation].Route()

// Client runs the shared project operations against one wire client. The
// retry policy is applied to every call.
type Client struct {
	wire   k0rdent.ClientInterface
	policy behavior.RetryPolicy
}

// FromClient builds a Client that sends through wire and retries according to
// policy.
func FromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Client {
	return Client{wire: wire, policy: policy}
}

// Receipt carries the checked project or the response needed for lifecycle
// policy. An identity mismatch marks a successful reply for another project.
type Receipt struct {
	Project          k0rdent.Project
	Answer           behavior.Response
	IdentityMismatch bool
}

// GetProjectInOrg reads one project. A successful reply that names another
// project or organization returns a Receipt with IdentityMismatch set and an
// error describing the mismatch.
func (c Client) GetProjectInOrg(ctx context.Context, org, id string, edits ...k0rdent.RequestEditorFn) (Receipt, error) {
	answer, err := behavior.Exchange(ctx, c.policy, http.MethodGet, getProjectOperation, func(ctx context.Context) (*http.Response, error) {
		return c.wire.GetProjectInOrg(ctx, org, id, edits...)
	})
	return readReceipt(answer, err, getProjectOperation, http.StatusOK, org, id)
}

// ListProjects reads one page of projects for the organization named in
// params. It returns the page as sent, so callers follow the cursor themselves.
func (c Client) ListProjects(ctx context.Context, params *k0rdent.ListProjectsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.ProjectPage, error) {
	return behavior.Call[k0rdent.ProjectPage](ctx, c.policy, http.MethodGet, "listProjects", func(ctx context.Context) (*http.Response, error) {
		return c.wire.ListProjects(ctx, params, edits...)
	}, http.StatusOK)
}

// CreateProjectInOrg creates a project in an organization. When the body asks
// for a specific ID, a created project with a different ID is an error.
func (c Client) CreateProjectInOrg(ctx context.Context, org string, body k0rdent.ProjectCreateRequest, edits ...k0rdent.RequestEditorFn) (Receipt, error) {
	const operation = "createProjectInOrg"
	var created *http.Response
	answer, err := behavior.Exchange(ctx, c.policy, http.MethodPost, operation, func(ctx context.Context) (*http.Response, error) {
		response, sendErr := c.wire.CreateProjectInOrg(ctx, org, body, edits...)
		if response != nil && response.StatusCode == http.StatusCreated {
			created = response
		}
		return response, sendErr
	})
	if answer.HTTP == nil {
		answer.HTTP = created
	}
	var id string
	if body.Id != nil {
		id = *body.Id
	}
	return readReceipt(answer, err, operation, http.StatusCreated, org, id)
}

// UpdateProjectInOrg patches a project and returns the updated project. A
// successful reply for another project or organization returns a Receipt with
// IdentityMismatch set and an error.
func (c Client) UpdateProjectInOrg(ctx context.Context, org, id string, body k0rdent.ProjectUpdateRequest, edits ...k0rdent.RequestEditorFn) (Receipt, error) {
	const operation = "updateProjectInOrg"
	answer, err := behavior.Exchange(ctx, c.policy, http.MethodPatch, operation, func(ctx context.Context) (*http.Response, error) {
		return c.wire.UpdateProjectInOrg(ctx, org, id, body, edits...)
	})
	return readReceipt(answer, err, operation, http.StatusOK, org, id)
}

// DeleteProjectInOrg deletes a project and returns the HTTP answer so the
// caller can apply its own absence policy.
func (c Client) DeleteProjectInOrg(ctx context.Context, org, id string, edits ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, c.policy, http.MethodDelete, "deleteProjectInOrg", func(ctx context.Context) (*http.Response, error) {
		return c.wire.DeleteProjectInOrg(ctx, org, id, edits...)
	})
}

func readReceipt(answer behavior.Response, err error, operation string, status int, org, id string) (Receipt, error) {
	if err != nil {
		return Receipt{Answer: answer}, err
	}
	got, err := behavior.Decode[k0rdent.Project](answer, operation, status)
	if err != nil {
		if operation == "createProjectInOrg" {
			return Receipt{Answer: answer}, err
		}
		return Receipt{}, err
	}
	if !matchesProject(got, org, id) {
		failure := k0rdent.NewAPIError(answer.HTTP, answer.Body)
		failure.Operation = operation
		failure.Message = "response identifies a different project or organization"
		return Receipt{IdentityMismatch: true}, failure
	}
	return Receipt{Project: got, Answer: answer}, nil
}

func matchesProject(got k0rdent.Project, org, id string) bool {
	if conflicts(got.OrganizationId, org) || conflicts(got.Id, id) {
		return false
	}
	if got.SelfLink == nil {
		return true
	}
	if id == "" && got.Id != nil {
		id = *got.Id
	}
	path, known := projectRoute.Params(*got.SelfLink)
	return !known || (path["orgId"] == org && (id == "" || path["id"] == id))
}

func conflicts(reported *string, expected string) bool {
	return expected != "" && reported != nil && *reported != "" && *reported != expected
}
