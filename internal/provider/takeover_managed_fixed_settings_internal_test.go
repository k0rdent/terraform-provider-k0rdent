package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_ManagedFixedSettingOmissionsPlanReplacement(t *testing.T) {
	cli := cliUnderTest(t)
	for _, tc := range []struct {
		kind, field       string
		explicit, omitted map[string]any
	}{
		{ownership.Subnet, "allocate_gateway", map[string]any{"allocate_gateway": true}, map[string]any{"allocate_gateway": nil}},
		{ownership.Subnet, nameDisplayName, map[string]any{nameDisplayName: "test subnet"}, map[string]any{nameDisplayName: nil}},
		{ownership.Subnet, nameDescription, map[string]any{nameDescription: "existing subnet"}, map[string]any{nameDescription: nil}},
		{ownership.Network, "dhcp_enabled", map[string]any{"evpn": takeoverEVPN(true)}, map[string]any{"evpn": takeoverEVPN(nil)}},
		{ownership.Cluster, "sudo", map[string]any{nameSSHAccess: takeoverSSHUser("sudo", "ALL=(ALL) NOPASSWD:ALL")}, map[string]any{nameSSHAccess: takeoverSSHUser("", nil)}},
		{ownership.Cluster, nameDisplayName, map[string]any{nameSSHAccess: takeoverSSHUser(nameDisplayName, "Ops user")}, map[string]any{nameSSHAccess: takeoverSSHUser("", nil)}},
		{ownership.InstanceGroup, "sudo", map[string]any{nameSSHAccess: takeoverSSHUser("sudo", "ALL=(ALL) NOPASSWD:ALL")}, map[string]any{nameSSHAccess: takeoverSSHUser("", nil)}},
		{ownership.InstanceGroup, nameDisplayName, map[string]any{nameSSHAccess: takeoverSSHUser(nameDisplayName, "Ops user")}, map[string]any{nameSSHAccess: takeoverSSHUser("", nil)}},
	} {
		t.Run(tc.kind+"/"+tc.field, func(t *testing.T) {
			t.Parallel()
			w := start(t, tc.kind, ownership.NoRow, ownership.Absent, ownership.NoProof)
			w.cli = cli
			w.set(tc.explicit)
			w.set(map[string]any{allowReplaceAttribute: true})
			if made := w.step(); made.failed() || made.row == nil || w.sent() != "create" {
				t.Fatalf("setup: errors %q %q, row present %t, writes %q", made.planErrs, made.applyErrs, made.row != nil, w.sent())
			}
			w.set(tc.omitted)
			w.p.forget()
			c := w.onTheCLI()
			c.save(w.row)
			errs, _, action := c.run(t.Context(), "plan")
			if len(errs) != 0 || action != coreReplace || w.sent() != "" {
				t.Errorf("omitting %s planned %q, errors %q, writes %q", tc.field, action, errs, w.sent())
			}
			w.set(map[string]any{allowReplaceAttribute: nil})
			c.configure()
			refused := c.apply(t.Context(), w.row)
			if len(refused.planErrs) != 0 || len(refused.applyErrs) == 0 || refused.action != coreUpdate ||
				refused.row == nil || refused.row.tainted || refused.deposed != nil ||
				w.boundTo(refused.row) != w.boundTo(w.row) || w.sent() != "" {
				t.Fatalf("unapproved change planned %q, errors %q %q, row present %t, writes %q",
					refused.action, refused.planErrs, refused.applyErrs, refused.row != nil, w.sent())
			}
			gone := c.destroyNow(t.Context(), refused.row)
			if gone.failed() || gone.row != nil || w.sent() != "delete" {
				t.Fatalf("destroy errors %q %q, row present %t, writes %q", gone.planErrs, gone.applyErrs, gone.row != nil, w.sent())
			}
		})
	}
}

func TestAccOwnership_ManagedSSHPlanShowsSudoDrift(t *testing.T) {
	cli := cliUnderTest(t)
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.NoProof)
	w.cli = cli
	w.set(map[string]any{nameSSHAccess: takeoverSSHUser("sudo", "ALL=(ALL) NOPASSWD:ALL")})
	made := w.step()
	if made.failed() || made.row == nil {
		t.Fatalf("setup: errors %q %q, row present %t", made.planErrs, made.applyErrs, made.row != nil)
	}
	// The saved row and configuration have no sudo. The fake's next read
	// returns sudo, standing for a grant made outside Terraform.
	row := *made.row
	var err error
	row.value, err = tftypes.Transform(row.value, func(at *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		steps := at.Steps()
		if len(steps) == 3 && steps[0] == tftypes.AttributeName(nameSSHAccess) && steps[2] == tftypes.AttributeName("sudo") {
			return tftypes.NewValue(tftypes.String, nil), nil
		}
		return v, nil
	})
	if err != nil || row.value.Equal(made.row.value) {
		t.Fatalf("could not prepare a row without sudo: %v", err)
	}
	w.set(map[string]any{nameSSHAccess: takeoverSSHUser("", nil)})
	c := w.onTheCLI()
	c.save(&row)
	noRefreshErrors, _, noRefresh := c.run(t.Context(), "plan", "-refresh=false")
	errs, warns, action := c.run(t.Context(), "plan")
	if len(noRefreshErrors) != 0 || noRefresh != coreNoOp || len(errs) != 0 || action != coreUpdate {
		t.Fatalf("with refresh: %q %q %q; without refresh: %q %q", action, errs, warns, noRefresh, noRefreshErrors)
	}
}
