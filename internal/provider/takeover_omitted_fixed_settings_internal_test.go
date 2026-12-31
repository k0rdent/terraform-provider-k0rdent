package provider

import (
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_TakeoverKeepsOmittedFixedSettings(t *testing.T) {
	cli := cliUnderTest(t)
	for _, tc := range []struct {
		kind      string
		had, want map[string]any
		observed  string
		value     any
	}{
		{ownership.Subnet, map[string]any{"allocate_gateway": true}, nil, "gateway", true},
		{ownership.Subnet, map[string]any{nameDisplayName: "test subnet"}, nil, "displayName", "test subnet"},
		{ownership.Subnet, map[string]any{nameDescription: "existing subnet"}, nil, "description", "existing subnet"},
		{ownership.Network, map[string]any{"evpn": takeoverEVPN(true)}, map[string]any{"evpn": takeoverEVPN(nil)}, "dhcpEnabled", true},
		{ownership.Cluster, map[string]any{nameSSHAccess: takeoverSSHUser("sudo", "ALL=(ALL) NOPASSWD:ALL")},
			map[string]any{nameSSHAccess: takeoverSSHUser("", nil)}, "sudo", "ALL=(ALL) NOPASSWD:ALL"},
		{ownership.Cluster, map[string]any{nameSSHAccess: takeoverSSHUser(nameDisplayName, "Ops user")},
			map[string]any{nameSSHAccess: takeoverSSHUser("", nil)}, "displayName", "Ops user"},
	} {
		t.Run(tc.kind+"/"+tc.observed, func(t *testing.T) {
			t.Parallel()
			w := foundAgain(t, tc.kind, ownership.TokenProof, tc.had, tc.want)
			w.cli = cli
			before := observedTakeoverSetting(w, tc.observed)
			if !reflect.DeepEqual(before, tc.value) {
				t.Fatalf("setup: got %s %v, want %v", tc.observed, before, tc.value)
			}
			out := w.step()
			if out.failed() || out.row == nil || w.sent() != "" {
				t.Fatalf("takeover errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
			}
			w.holds(w.uid)
			if after := observedTakeoverSetting(w, tc.observed); !reflect.DeepEqual(after, before) {
				t.Errorf("the takeover changed %s from %v to %v", tc.observed, before, after)
			}
			c := w.onTheCLI()
			c.save(out.row)
			if errs, warns, action := c.run(t.Context(), "plan"); len(errs) != 0 || action != coreUpdate {
				t.Fatalf("the managed plan is %q, errors %q, warnings %q", action, errs, warns)
			}
			retry := c.next(t.Context())
			if !retry.failed() || retry.row == nil || w.boundTo(retry.row) != w.uid || w.sent() != "" {
				t.Fatalf("reapplying with the omission: errors %q %q, writes %q", retry.planErrs, retry.applyErrs, w.sent())
			}
			containsAll(t, "recovery advice", strings.Join(retry.applyErrs, "\n"),
				"The omitted setting needs a replacement", "terraform state show '<address>'",
				"Copy the value shown in state into the configuration", "terraform plan")
			show := exec.CommandContext(t.Context(), cli, "state", "show", "-no-color", ResourceName(w.kind.suffix)+".it")
			show.Dir = c.dir
			show.Env = append(os.Environ(), "TF_REATTACH_PROVIDERS="+c.serve(t.Context()), "CHECKPOINT_DISABLE=1")
			state, err := show.CombinedOutput()
			if err != nil || !strings.Contains(string(state), fmt.Sprint(before)) {
				t.Fatalf("reading the retained value: %v\n%s", err, state)
			}
			w.set(tc.had)
			c.configure()
			if done := c.next(t.Context()); done.failed() || done.action != coreNoOp || w.sent() != "" {
				t.Fatalf("applying with the recorded value: action %q, errors %q %q, writes %q", done.action, done.planErrs, done.applyErrs, w.sent())
			}
			w.hasNothingToDo()
			if after := observedTakeoverSetting(w, tc.observed); !reflect.DeepEqual(after, before) {
				t.Errorf("the takeover changed %s from %v to %v", tc.observed, before, after)
			}
		})
	}
}

func takeoverEVPN(dhcp any) map[string]any {
	return map[string]any{"service_type": "l3vpn", "vlan_id": "auto", "dhcp_enabled": dhcp}
}

func takeoverSSHUser(field string, value any) []any {
	user := map[string]any{"username": "ops", "ssh_public_keys": []any{keyA}}
	if field != "" {
		user[field] = value
	}
	return []any{user}
}

func observedTakeoverSetting(w *ownedWorld, field string) any {
	w.t.Helper()
	if w.cell.Kind.Name == ownership.Cluster {
		raw := w.reads("/ssh-access")
		if users, ok := raw.([]any); ok && len(users) == 1 {
			if user, ok := users[0].(map[string]any); ok {
				return user[field]
			}
		}
		w.t.Fatalf("expected one SSH user, got %v", raw)
	}
	value := w.live()[field]
	if field == "gateway" {
		return value != nil && value != ""
	}
	return value
}
