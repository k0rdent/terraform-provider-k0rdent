package iam_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/iam"
)

func TestProjectCredentialChecksReportedScope(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		refused     bool
	}{
		{name: "legacy reply"},
		{name: "matching scope", extra: `,"projectId":"project","placement":"region:region","scope":"project"`},
		{name: "other project", extra: `,"projectId":"other"`, refused: true},
		{name: "other region", extra: `,"placement":"region:other"`, refused: true},
		{name: "platform credential", extra: `,"scope":"platform"`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := projectCredentialReply(t, `{"id":"credential","state":"ACTIVE","currentVersion":4294967297,"materialAttributes":{"fingerprint":"SHA256:example"}`+tc.extra+`}`)
			record, err := client.GetProjectCredential(t.Context(), "region", "project", "credential")
			if tc.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "getProjectCredential" || failure.RequestID != "project-credential" || record.Fingerprint() != "" || record.Id != nil {
					t.Fatalf("credential returned %+v, %v", record, err)
				}
				return
			}
			if err != nil || record.Fingerprint() != "SHA256:example" || record.CurrentVersion != 4294967297 || record.Revoked() {
				t.Fatalf("credential returned %+v, %v", record, err)
			}
		})
	}
}

func TestProjectCredentialRequiresTheRequestedID(t *testing.T) {
	for _, body := range []string{`{}`, `{"id":"other"}`} {
		client := projectCredentialReply(t, body)
		record, err := client.GetProjectCredential(t.Context(), "region", "project", "credential")
		if err == nil || record.Id != nil {
			t.Fatalf("reply %s returned %+v, %v", body, record, err)
		}
	}
}

func projectCredentialReply(t *testing.T, body string) iam.Catalog {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "project-credential")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return iam.Catalog{Wire: wire}
}
