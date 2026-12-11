package sdk_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestClusterSSHAccessChecksUsersAndCredentialScope(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		rows       int
		status     int
	}{
		{name: "empty cluster", body: `[]`},
		{name: "older inline key", body: `[{"username":"ops","sshPublicKeys":["ssh-ed25519 example"]}]`, rows: 1},
		{name: "local reference", body: `[{"username":"ops","sshPublicKeyCredentials":["/v1/regions/region/projects/project/credentials/key"]}]`, rows: 1},
		{name: "null user list", body: `null`, status: http.StatusOK},
		{name: "missing username", body: `[{"displayName":"Operations"}]`, status: http.StatusOK},
		{name: "repeated username", body: `[{"username":"ops"},{"username":"ops"}]`, status: http.StatusOK},
		{name: "another project", body: `[{"username":"ops"},{"username":"admin","sshPublicKeyCredentials":["/v1/regions/region/projects/other/credentials/key"]}]`, status: http.StatusOK},
		{name: "another region", body: `[{"username":"ops","sshPublicKeyCredentials":["/v1/regions/other/projects/project/credentials/key"]}]`, status: http.StatusOK},
		{name: "route absent", body: `<html>Not found</html>`, status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				answer := sdkJSONReply(status, tc.body)
				answer.Header.Set("X-Request-Id", "ssh-access")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			users, err := client.ListClusterSSHAccess(t.Context(), "region", "project", "cluster")
			if tc.status != 0 {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if users != nil || !ok || failure.StatusCode != tc.status || failure.Operation != "listClusterSshAccess" || failure.RequestID != "ssh-access" {
					t.Fatalf("SSH users returned %+v, %v", users, err)
				}
				return
			}
			if err != nil || users == nil || len(users) != tc.rows {
				t.Fatalf("SSH users returned %+v, %v", users, err)
			}
		})
	}
}
