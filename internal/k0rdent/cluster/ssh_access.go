package cluster

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// SSHAccessReader reads the SSH users granted access to a cluster. Policy
// controls retries and request timeouts.
type SSHAccessReader struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

var sshCredentialRoute = k0rdent.Operations["getProjectCredential"].Route()

// ListClusterSshAccess returns the SSH users allowed into a cluster. It fails
// when the reply omits or repeats a username, or when it names a credential
// outside the cluster's region or project.
//
//nolint:revive,staticcheck // The provider's operation check matches the generated name.
func (r SSHAccessReader) ListClusterSshAccess(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) ([]k0rdent.SshUser, error) {
	const operation = "listClusterSshAccess"
	answer, err := behavior.Send(ctx, r.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.ListClusterSshAccess(ctx, region, project, id, edits...)
	})
	if err != nil {
		return nil, err
	}
	users, err := behavior.Decode[[]k0rdent.SshUser](answer, operation, http.StatusOK)
	if err != nil {
		return nil, err
	}
	if problem := sshUserListProblem(users, region, project); problem != "" {
		failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
		failure.Message = problem
		return nil, failure
	}
	return users, nil
}

func sshUserListProblem(users []k0rdent.SshUser, region, project string) string {
	seen := make(map[string]bool, len(users))
	for _, user := range users {
		if user.Username == "" || seen[user.Username] {
			return "response has a missing or repeated SSH username"
		}
		seen[user.Username] = true
		if !sshReferencesMatch(user.SshPublicKeyCredentials, region, project) {
			return "response refers to an SSH credential outside the cluster's region or project"
		}
	}
	return ""
}

func sshReferencesMatch(refs *[]string, region, project string) bool {
	if refs == nil {
		return true
	}
	for _, ref := range *refs {
		if params, known := sshCredentialRoute.Params(ref); known && (params["region"] != region || params["project"] != project) {
			return false
		}
	}
	return true
}
