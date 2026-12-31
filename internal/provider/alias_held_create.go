package provider

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

// A single provider configuration can use different processes during plan and
// apply. The create's planned private data identifies its part of the plan.
var aliasCreatorKey = privateKey[string]{"alias_creator", "which process planned the create"}

type aliasCreatorContextKey struct{}

func stampAliasCreator(resp *tfprotov6.PlanResourceChangeResponse) error {
	private, err := setPrivateValue(resp.PlannedPrivate, aliasCreatorKey.name, strconv.Itoa(os.Getpid()))
	if err == nil {
		resp.PlannedPrivate = private
	}
	return err
}

func (s *createSubmission) refusesAliasToken(ctx context.Context, live createLookup) bool {
	c := s.c
	if !c.key.matchesAliasToken(live) {
		return false
	}
	meta, ok := ctx.Value(aliasApplyKey{}).(*Meta)
	if !ok || meta == nil {
		return false
	}
	pid, planned := ctx.Value(aliasCreatorContextKey{}).(string)
	kind := strings.TrimPrefix(c.resourceName, ResourcePrefix())
	if !planned || !meta.aliasKeepsObject(live.uid, kind, pid, "", meta.lateAliasCreators(kind, c.key.configuredToken())...) {
		return false
	}
	refusal := heldAliasRefusal(c.kind, c.key.id)
	s.diags.AddError(refusal.Summary, "The provider sent no takeover request and recorded no new resource in state. "+refusal.Detail)
	return true
}

// When an ID is unknown, Terraform Core can start a new process to plan the
// same create after its dependencies finish. Both processes can serve the same alias.
func (m *Meta) noteLateAliasCreator(ctx context.Context, kind string, config tfsdk.Config) {
	if ctx.Value(aliasPlanKey{}) == nil || m.command == "" || config.Schema == nil {
		return
	}
	if _, has := config.Schema.GetAttributes()[createTokenAttribute]; !has {
		return
	}
	var diags diag.Diagnostics
	token := configuredCreateToken(ctx, config, &diags)
	if diags.HasError() || token.IsNull() {
		return
	}
	root, dir := m.aliasObject(tokenDigest(token.ValueString()), "late-create-"+kind)
	stampAliasFact(root, dir, aliasLateCreate, strconv.Itoa(os.Getpid()), "")
}

func (m *Meta) lateAliasCreators(kind, token string) (planners []string) {
	if m.command == "" {
		return nil
	}
	for _, seenToken := range []string{token, ""} {
		root, dir := m.aliasObject(tokenDigest(seenToken), "late-create-"+kind)
		if root == nil {
			return planners
		}
		facts, err := fs.ReadDir(root.FS(), dir)
		if err != nil {
			continue
		}
		for _, fact := range facts {
			if pid, ok := strings.CutPrefix(fact.Name(), string(aliasLateCreate)+"-"); ok {
				planners = append(planners, strings.TrimSuffix(pid, "-"))
			}
		}
	}
	return planners
}

func heldAliasRefusal(kind, id string) createRefusal {
	return createRefusal{
		Summary: "Another provider alias already holds the " + kind,
		Detail: redactDiagnosticText(fmt.Sprintf("Another address in this plan keeps the %s %q. "+
			"To create a separate object, give this address its own `create_token` and its own `id` if you set one. "+
			"To rename the address, remove the old resource block, add a `moved` block from the old address to this one, then run `terraform apply`.", kind, id)),
	}
}

func (k createKey) matchesAliasToken(live createLookup) bool {
	return k.durableToken && (k.token != "" && k.token == live.token || k.provesDerivedID(k.id, live.token))
}

func aliasReplacementTokenPlanner(ctx context.Context, seen seenCreate) string {
	if ctx.Value(aliasPlanKey{}) == nil || !seen.key.matchesAliasToken(seen.live) {
		return ""
	}
	return strconv.Itoa(os.Getpid())
}
