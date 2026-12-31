package acceptance

import (
	"net/http"
	"testing"
)

func TestAccInstanceGroup_422GuidanceNamesTheSettingToCorrect(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it sends a create refusal from a fixture")
	const sshAdvice = "Set `ssh_access`"
	const poolAdvice = "Check each `node_pool`"
	for _, tc := range []struct{ name, field, message, detail, want, wrong string }{
		{"pool-needs-ssh", "nodePools", "nodePools: pool workers needs sshAccess for this machine type", "", sshAdvice, poolAdvice},
		{"pool-missing", "nodePools", "no pool named sshAccess", "", poolAdvice, sshAdvice},
		{"ssh-field", "sshAccess", "invalid instance group", "", sshAdvice, poolAdvice},
		{"ssh-colon", "", "sshAccess: required", "", sshAdvice, poolAdvice},
		{"ssh-is-required", "", "sshAccess is required for this cluster type", "", sshAdvice, poolAdvice},
		{"ssh-required", "", "sshAccess required for node pool workers", "", sshAdvice, poolAdvice},
		{"ssh-must-be-set", "", "sshAccess must be set for node pool workers", "", sshAdvice, poolAdvice},
		{"ssh-empty", "", "sshAccess cannot be empty", "", sshAdvice, poolAdvice},
		{"ssh-detail", "", "invalid instance group", "sshAccess must be set for node pool workers", sshAdvice, poolAdvice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodPost || req.URL.Path != poolComputeCollection("instance-groups") {
					return false
				}
				body := map[string]any{"code": 422, "reason": "INVALID_ARGUMENT", "message": tc.message}
				if tc.field != "" {
					body["details"] = []map[string]any{{"metadata": map[string]string{"field": tc.field}}}
				}
				if tc.detail != "" {
					body["details"] = []map[string]any{{"message": tc.detail}}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				writeAcceptanceFixture(t, w, map[string]any{"error": body})
				return true
			})
			c.write(instanceGroupConfig("acc-guidance-"+tc.name, 1))
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Errorf("apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "apply", out, tc.message, tc.want)
			mustNotSay(t, "apply", out, tc.wrong)
			requireNoManagedState(t, c)
		})
	}
}
