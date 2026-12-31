//go:build unix

package acceptance

import (
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"testing"
)

func TestAccLegacySecurityGroup_DestroyKeepsDifferentRules(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it replaces a group outside Terraform")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"refresh", nil},
		{"no-refresh", []string{withoutRefresh}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			name := dashed("uid-replaced-rules", tc.name)
			object := scopedAPIPath("/networking/security-groups")(name)
			config := strings.Replace(securityGroupConfig(name, false), `  tags         = { team = "ml" }`, "", 1)
			c.write(config)
			c.must("apply", "-auto-approve")
			t.Cleanup(func() { removeInterruptedReplacementFromFake(t, object) })
			original := fakeUID(t, object)
			firstReleaseRow(t, c, securityGroupAddr)
			replacement := replaceLegacySecurityGroup(t, object, name)
			if replacement == original {
				t.Fatal("the fake kept the original UID")
			}

			c.must(append([]string{"plan", "-destroy", "-out=destroy.tfplan"}, tc.args...)...)
			before, err := fakeServed(http.MethodDelete, object)
			if err != nil {
				t.Fatal(err)
			}
			out, code := c.runCode("apply", "destroy.tfplan")
			if code != 1 {
				t.Fatalf("destroy apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "destroy apply", out, "Could not recover a row from v0.1.0", "ingress or egress rules differ",
				"terraform state rm '<address>'", "terraform import '<address>' '<region>/<project>/<id>'")
			if after, err := fakeServed(http.MethodDelete, object); err != nil || after != before {
				t.Fatalf("the refused destroy sent %d deletes: %v", after-before, err)
			}
			if got := fakeUID(t, object); got != replacement {
				t.Fatalf("the replacement UID is %q, want %q", got, replacement)
			}
			if got := c.must("state", "list"); strings.TrimSpace(got) != securityGroupAddr {
				t.Fatalf("the refused destroy changed the state list:\n%s", got)
			}
			if got := c.heldUID(securityGroupAddr); got != "" {
				t.Fatalf("the refused destroy recorded UID %q", got)
			}

			c.must("state", "rm", securityGroupAddr)
			if tc.name == "no-refresh" {
				c.must("import", securityGroupAddr, accRegion+"/"+accProject+"/"+name)
				c.must("destroy", "-auto-approve")
				awaitFakeGone(t, object)
				return
			}
			c.write("")
			c.must("destroy", "-auto-approve")
			if got := fakeUID(t, object); got != replacement {
				t.Fatalf("removing the row changed the replacement UID to %q", got)
			}
		})
	}
}

func replaceLegacySecurityGroup(t *testing.T, object, name string) string {
	t.Helper()
	_, body, err := readFake(object)
	var original struct {
		Rules json.RawMessage `json:"rules"`
	}
	if err != nil || json.Unmarshal(body, &original) != nil || !strings.Contains(string(original.Rules), `"destinationPortRange":"22"`) {
		t.Fatalf("could not read the original rules: %s %v", body, err)
	}
	rules := json.RawMessage(strings.Replace(string(original.Rules), `"destinationPortRange":"22"`, `"destinationPortRange":"2222"`, 1))
	removeInterruptedReplacementFromFake(t, object)
	if err := postFake(path.Dir(object), string(mustJSON(t, map[string]any{
		"id": name, "displayName": "acceptance", "rules": rules,
	}))); err != nil {
		t.Fatal(err)
	}
	awaitSettled(t, object)
	return fakeUID(t, object)
}
