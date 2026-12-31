package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-log/tfsdklog"
)

func TestSSHAccessTraceOmitsKeys(t *testing.T) {
	server := WrapProtocolServer(providerserver.NewProtocol6(New("test")())())
	for _, resource := range []string{"k0rdent_kubernetes_cluster", "k0rdent_instance_group"} {
		for _, key := range []struct{ name, text, marker string }{
			{"public", "ssh-ed25519 public-key-test-marker", "public-key-test-marker"},
			{"public with a quoted comment", `ssh-ed25519 public-key-test-marker "comment-marker"`, "comment-marker"},
			{"private", "-----BEGIN OPENSSH PRIVATE KEY-----\nprivate-key-test-marker\n-----END OPENSSH PRIVATE KEY-----", "private-key-test-marker"},
		} {
			t.Run(resource+"/"+key.name, func(t *testing.T) {
				logPath := filepath.Join(t.TempDir(), "trace.log")
				t.Setenv("TF_LOG", "TRACE")
				t.Setenv("TF_LOG_PATH", logPath)
				t.Setenv("TF_ACC_LOG_PATH", "")
				t.Setenv("TF_LOG_PATH_MASK", "")
				ctx := tfsdklog.ContextWithTestLogging(t.Context(), t.Name())
				ctx = tfsdklog.NewRootSDKLogger(ctx)
				encodedKey, err := json.Marshal(key.text)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{
					TypeName: resource,
					Config:   &tfprotov6.DynamicValue{JSON: []byte(`{"ssh_access":[{"username":"ops","ssh_public_keys":[` + string(encodedKey) + `]}]}`)},
				})
				if err != nil {
					t.Fatal(err)
				}
				var rejected bool
				for _, diag := range resp.Diagnostics {
					rejected = rejected || strings.Contains(diag.Detail, "looks like a private key")
				}
				if rejected != (key.name == "private") {
					t.Fatalf("private-key diagnostic present = %v", rejected)
				}
				trace, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(trace), "Calling provider defined validator.List") {
					t.Fatal("validation trace is missing")
				}
				if strings.Contains(string(trace), key.marker) {
					t.Error("the validation trace contains the SSH key")
				}
			})
		}
	}
}
