package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryImportSparse(t *testing.T) {
	for _, kind := range []string{"subnet", "VPC peering"} {
		t.Run(kind, func(t *testing.T) {
			p, r := resumableRunWithTimeouts(t, kind, nil)

			r.config = withValues(t, r.config, map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, nil), createTokenAttribute: str("token")})
			null := tftypes.NewValue(r.obj, nil)
			pl := r.plan(null, nil)
			id := recoveryValue(t, pl.state, "id")
			t.Log(id)
			var name string
			if err := id.As(&name); err != nil {
				t.Fatal(err)
			}
			p.id = name
			p.body["id"] = name
			p.answer = func(req *http.Request, b map[string]any) {
				if req.Method == "POST" {
					delete(b, "uid")
					p.refuseRead()
				}
			}
			g := r.apply(t.Context(), null, pl)
			parent := map[string]string{"subnet": "n1", "VPC peering": "near"}[kind]
			if text := protoDiagText(g.diags); !strings.Contains(text, "terraform import <address> test/elsewhere/"+parent+"/"+name) || strings.Contains(text, "pass the same") || !strings.Contains(text, "locate") {
				t.Error(text)
			}
		})
	}
}
func TestRecoveryKeepWarning(t *testing.T) {
	p := hardwarePlatform(t, "cluster")
	r := hardwareRun(t, "cluster", p, nil, nil)
	null := tftypes.NewValue(r.obj, nil)
	f := interruptApplyAfterReads(r, p, null, r.plan(null, nil), 1)
	if stateOf(t, f.state) != "creating" || !keptInterrupt(f.diags) {
		t.Fatal("expected an interrupted create kept untainted")
	}
	r.config = withValues(t, r.config, map[string]tftypes.Value{onCreateTimeoutAttribute: str("keep")})
	pl := r.plan(null, nil)
	if !strings.Contains(strings.Join(pl.warnings, " "), "untaint") {
		t.Fatal(pl.warnings)
	}
}

func TestClaimReplacementCommand(t *testing.T) {
	var ds diag.Diagnostics
	(claimedObject{kind: "network", id: "n1"}).warnPlatformChosen(&ds, []string{"fabric"})
	containsAll(t, "replacement", diagText(ds), "terraform apply -replace=<address>", "fresh `create_token`")
}

func TestTimeoutStatesRiskOnce(t *testing.T) {
	for _, kind := range []string{nameCluster, nameNetwork, "instance group", "file store"} {
		text := untaintAdvice(kind, strings.ReplaceAll(kind, " ", "_"))
		containsAll(t, kind, text, "terraform untaint <address>\n    terraform apply", "Don't run `terraform apply` first", "Terraform plans to replace a tainted resource.", "destroy-first", "create-before-destroy")
		if strings.Count(text, "can destroy") != 1 {
			t.Errorf("%s: %s", kind, text)
		}
	}
}

func TestMatchedTokenRecoveryDoesNotRequireManualSteps(t *testing.T) {
	for _, adopt := range []bool{true, false} {
		var ds diag.Diagnostics
		(existing{kind: nameCluster, id: "c1", state: creatingState}).warnTokenMatch(&ds, adopt)
		text := diagText(ds)
		if strings.Contains(text, "terraform untaint") || !strings.Contains(text, "tainted row") || !strings.Contains(text, "untaint") {
			t.Error(text)
		}
	}
}
