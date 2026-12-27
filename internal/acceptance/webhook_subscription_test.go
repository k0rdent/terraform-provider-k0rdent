package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/terraform-plugin-testing/config"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var (
	webhookType               = provider.ResourceName("webhook_subscription")
	webhookAddr               = webhookType + ".test"
	webhookDataType           = provider.ResourceName("webhook_subscription")
	webhooksDataType          = provider.ResourceName("webhook_subscriptions")
	webhookDeliveriesDataType = provider.ResourceName("webhook_deliveries")
)

// webhookSecretPrefix starts each signing secret passed as a variable. The
// sha256 secrets webhookConfigFixedSecret derives have no prefix. Gate S4
// searches the trace log and the fake's log for the prefix, and the tests that
// call checkNoSecretInState search state for the whole secret.
const webhookSecretPrefix = "acc-whsec-"

// webhookSecret is a signing secret of the length the contract asks for, at
// least 32 characters, that names the step it belongs to.
func webhookSecret(label string) string {
	s := webhookSecretPrefix + label
	for len(s) < 40 {
		s += "-0123456789"
	}
	return s
}

// webhookURL is an endpoint whose host starts with the sweep prefix, which is
// how the sweeper knows a subscription is this suite's: the platform picks
// the id, so the id can't say.
func webhookURL(name string) string {
	return "https://acc-hooks.example.test/" + name
}

// webhookConfig is the resource at <type>.test. A nil eventTypes leaves the
// filter out. A version above 0 sets `secret_wo` from the ephemeral variable
// webhook_secret, which webhookVars fills in, and leaves the secret to the
// platform at 0.
//
// The secret goes through a variable rather than a literal because the test
// framework writes each step's configuration to the trace log, and gate S4
// would rightly find it there. It's also how a configuration should hand one
// over: an ephemeral variable, which Terraform never stores either.
func webhookConfig(url string, eventTypes []string, version int, extra string) string {
	var b strings.Builder
	if version > 0 {
		b.WriteString("variable \"webhook_secret\" {\n  type      = string\n  sensitive = true\n  ephemeral = true\n}\n\n")
	}
	fmt.Fprintf(&b, "resource %q \"test\" {\n  url = %q\n", webhookType, url)
	if eventTypes != nil {
		quoted := make([]string, len(eventTypes))
		for i, e := range eventTypes {
			quoted[i] = fmt.Sprintf("%q", e)
		}
		fmt.Fprintf(&b, "  event_types = [%s]\n", strings.Join(quoted, ", "))
	}
	if version > 0 {
		fmt.Fprintf(&b, "  secret_wo         = var.webhook_secret\n  secret_wo_version = %d\n", version)
	}
	b.WriteString(extra)
	b.WriteString("}\n")
	return string(hclwrite.Format([]byte(b.String())))
}

// webhookConfigFixedSecret is the resource at <type>.test under a secret
// derived from seed in the configuration itself, at version 1, for a case that
// takes a bare configuration and no variables. The derived value is never
// written down anywhere a log keeps, and seed isn't a secret.
func webhookConfigFixedSecret(url string, eventTypes []string, seed string) string {
	config := strings.Replace(webhookConfig(url, eventTypes, 1, ""), "var.webhook_secret", fmt.Sprintf("sha256(%q)", seed), 1)
	return config[strings.Index(config, "resource "):]
}

// webhookVars hands a step its signing secret, or nothing for "".
func webhookVars(secret string) config.Variables {
	if secret == "" {
		return nil
	}
	return config.Variables{"webhook_secret": config.StringVariable(secret)}
}

// webhookPath is the fake store's row for a subscription. The API has no read
// of one subscription, so this path exists only behind the harness's owner
// token, where the store answers it.
func webhookPath(a map[string]string) string {
	return "/v1/regions/global/notifications/webhooks/" + a["id"]
}

// webhookRow is what the fake's store holds for a subscription, signing
// secrets included. The API never answers either secret after the call that
// set it, which is why the provider can't check them and this can.
type webhookRow struct {
	ID             string   `json:"id"`
	URL            string   `json:"url"`
	EventTypes     []string `json:"event_types"`
	SigningSecret  string   `json:"signing_secret"`
	PreviousSecret string   `json:"previous_secret"`
	SecretVersion  int      `json:"secret_version"`
}

func readWebhookRow(id string) (webhookRow, error) {
	var row webhookRow
	status, body, err := readFakeStore(webhookPath(map[string]string{"id": id}))
	if err != nil {
		return row, err
	}
	if status != http.StatusOK {
		return row, fmt.Errorf("the fake's store answered %d for subscription %s: %s", status, id, body)
	}
	return row, json.Unmarshal(body, &row)
}

// checkWebhookRow reads the subscription the state names from the fake's
// store and hands it to check. A real API reads back no signing secret and
// serves no subscription by id, so in a real-API run it checks nothing and
// says so.
func checkWebhookRow(check func(webhookRow) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		if realAPI {
			fmt.Fprintln(os.Stderr, "acceptance: a webhook subscription's signing secret is only in the fake's store, so it wasn't checked")
			return nil
		}
		rs, ok := s.RootModule().Resources[webhookAddr]
		if !ok {
			return fmt.Errorf("%s is not in state", webhookAddr)
		}
		row, err := readWebhookRow(rs.Primary.ID)
		if err != nil {
			return err
		}
		return check(row)
	}
}

// checkSigning asserts the secret the platform signs with now, and the one it
// still accepts from before a rotation ("" for none).
func checkSigning(current, previous string) resource.TestCheckFunc {
	return checkWebhookRow(func(row webhookRow) error {
		if row.SigningSecret != current {
			return fmt.Errorf("the platform signs with a secret of %d characters that isn't the one "+
				"configured", len(row.SigningSecret))
		}
		if row.PreviousSecret != previous {
			return fmt.Errorf("the platform's previous secret is %d characters, want %d",
				len(row.PreviousSecret), len(previous))
		}
		return nil
	})
}

// checkNoSecretInState fails if any attribute of any resource in the state
// holds one of secrets. Write-only is the whole reason the secret can be
// configured at all (no secret in state), so it's checked against
// the state Terraform wrote rather than assumed from the schema.
func checkNoSecretInState(secrets ...string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		for addr, rs := range s.RootModule().Resources {
			for name, v := range rs.Primary.Attributes {
				for _, secret := range secrets {
					if strings.Contains(v, secret) {
						return fmt.Errorf("%s.%s holds a signing secret", addr, name)
					}
				}
			}
		}
		return nil
	}
}

// checkWebhookGone is the CheckDestroy for a subscription.
var checkWebhookGone = checkGone(webhookType, webhookPath)

// importedWebhookTimestamps checks that an import read the rotation timestamps
// into the before side of the adopted resource's planned change.
type importedWebhookTimestamps struct {
	address                            string
	rotatedAt, previousSecretExpiresAt *string
}

func (want importedWebhookTimestamps) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	for _, rc := range req.Plan.ResourceChanges {
		if rc.Address != want.address {
			continue
		}
		before, ok := rc.Change.Before.(map[string]any)
		if !ok {
			resp.Error = fmt.Errorf("%s has before state %T, want an object", want.address, rc.Change.Before)
			return
		}
		for _, attribute := range []struct {
			name string
			want *string
		}{
			{name: "rotated_at", want: want.rotatedAt},
			{name: "previous_secret_expires_at", want: want.previousSecretExpiresAt},
		} {
			got := before[attribute.name]
			if got == nil {
				resp.Error = fmt.Errorf("%s imported %s is null, want %q", want.address, attribute.name, *attribute.want)
				return
			}
			if got != *attribute.want {
				resp.Error = fmt.Errorf("%s imported %s %v, want %q", want.address, attribute.name, got, *attribute.want)
				return
			}
		}
		return
	}
	resp.Error = fmt.Errorf("%s is not in the plan", want.address)
}

// testAccWebhookImportRotated uses its own TestCase, and therefore its own
// working directory. Ending at the import keeps a later non-refresh plan from
// attributing configured secrets to this import.
func testAccWebhookImportRotated(t *testing.T) {
	t.Helper()
	url := webhookURL("import-rotated")
	events := []string{"io.k0rdent.cluster.ready.v1", "io.k0rdent.cluster.failed.v1"}
	first, second := webhookSecret("import-first"), webhookSecret("import-second")
	var id, rotatedAt, previousSecretExpiresAt string
	recordTimestamp := func(attribute string, into *string) resource.TestCheckFunc {
		return recordTestCheckResourceAttrWith(webhookAddr, attribute, func(got string) error {
			if got == "" {
				return fmt.Errorf("%s is empty after rotation", attribute)
			}
			*into = got
			return nil
		})
	}
	adoptedAddr := webhookType + ".adopted"
	adoptedWithoutSecret := strings.Replace(webhookConfig(url, events, 0, `  lifecycle {
    precondition {
      condition     = var.adopted_id != ""
      error_message = "adopted_id is empty."
    }
  }
`), `"test"`, `"adopted"`, 1)
	importRotated := adoptedWithoutSecret + fmt.Sprintf(`
variable "adopted_id" {
  type = string
}
removed {
  from = %[1]s.test
  lifecycle { destroy = false }
}
import {
  to = %[1]s.adopted
  id = var.adopted_id
}
`, webhookType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          webhookConfig(url, events, 1, ""),
				ConfigVariables: webhookVars(first),
				Check: func(s *terraform.State) error {
					id = s.RootModule().Resources[webhookAddr].Primary.ID
					return nil
				},
			},
			{
				Config:          webhookConfig(url, events, 2, ""),
				ConfigVariables: webhookVars(second),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTimestamp("rotated_at", &rotatedAt),
					recordTimestamp("previous_secret_expires_at", &previousSecretExpiresAt),
				),
			},
			{
				Config:             importRotated,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
				ConfigVariables: config.Variables{
					"adopted_id": lazyString{&id},
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(adoptedAddr, plancheck.ResourceActionNoop),
					importedWebhookTimestamps{
						address: adoptedAddr, rotatedAt: &rotatedAt, previousSecretExpiresAt: &previousSecretExpiresAt,
					},
				}},
			},
		},
	})
}

// The lifecycle, and the reason the resource exists in this shape: a new
// secret is a rotation of the same subscription, never a replacement.
//
// Rotation keeps the id, so the endpoint's delivery history and everything
// queued for it survive, which a delete and a create would lose. The overlap
// the platform keeps by default is what lets receivers move to the new secret
// at their own pace, so the previous secret has to still be accepted after a
// rotation, and gone after one asked to cut over at once.
func TestAccWebhook_Subscription(t *testing.T) {
	t.Parallel()
	url := webhookURL("lifecycle")
	events := []string{"io.k0rdent.cluster.ready.v1", "io.k0rdent.cluster.failed.v1"}
	first, second, third := webhookSecret("first"), webhookSecret("second"), webhookSecret("third")
	var id string

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          webhookConfig(url, events, 1, ""),
				ConfigVariables: webhookVars(first),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					known(webhookAddr, "secret_version", knownvalue.Int64Exact(1)),
					known(webhookAddr, "rotated_at", knownvalue.Null()),
					known(webhookAddr, "previous_secret_expires_at", knownvalue.Null()),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr(webhookAddr, "id", uuidPattern),
					recordTestCheckResourceAttr(webhookAddr, "url", url),
					recordTestCheckResourceAttr(webhookAddr, "event_types.#", "2"),
					resource.TestCheckTypeSetElemAttr(webhookAddr, "event_types.*", events[0]),
					resource.TestCheckTypeSetElemAttr(webhookAddr, "event_types.*", events[1]),
					recordTestCheckResourceAttr(webhookAddr, "secret_wo_version", "1"),
					resource.TestCheckNoResourceAttr(webhookAddr, "secret_wo"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "1"),
					recordTestCheckResourceAttr(webhookAddr, "is_active", "true"),
					resource.TestCheckNoResourceAttr(webhookAddr, "disabled_at"),
					recordTestCheckResourceAttr(webhookAddr, "rotation_overlap", "true"),
					recordTestCheckResourceAttrSet(webhookAddr, "created_at"),
					resource.TestCheckNoResourceAttr(webhookAddr, "rotated_at"),
					resource.TestCheckNoResourceAttr(webhookAddr, "previous_secret_expires_at"),
					checkSigning(first, ""),
					checkNoSecretInState(first),
					func(s *terraform.State) error {
						id = s.RootModule().Resources[webhookAddr].Primary.ID
						return nil
					},
				),
			},
			{Config: webhookConfig(url, events, 1, ""), ConfigVariables: webhookVars(first), PlanOnly: true},
			{
				// A new secret, and the version bumped to say so. Terraform
				// never stores the secret, so the version is the only change
				// a plan can see.
				Config:          webhookConfig(url, events, 2, ""),
				ConfigVariables: webhookVars(second),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
					unknownAfterApply(webhookAddr, "secret_version"),
					unknownAfterApply(webhookAddr, "rotated_at"),
					unknownAfterApply(webhookAddr, "previous_secret_expires_at"),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(webhookAddr, "secret_wo_version", "2"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "2"),
					recordTestCheckResourceAttrSet(webhookAddr, "rotated_at"),
					recordTestCheckResourceAttrSet(webhookAddr, "previous_secret_expires_at"),
					checkSigning(second, first),
					checkNoSecretInState(first, second),
				),
			},
			{Config: webhookConfig(url, events, 2, ""), ConfigVariables: webhookVars(second), PlanOnly: true},
			{
				// The cutover a leaked secret calls for: the previous one is
				// dropped rather than kept for the overlap window.
				Config:          webhookConfig(url, events, 3, "  rotation_overlap = false\n"),
				ConfigVariables: webhookVars(third),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "3"),
					recordTestCheckResourceAttr(webhookAddr, "rotation_overlap", "false"),
					resource.TestCheckNoResourceAttr(webhookAddr, "previous_secret_expires_at"),
					checkSigning(third, ""),
					checkNoSecretInState(first, second, third),
				),
			},
			{
				// Turning the overlap back on is a setting for the next
				// rotation. It sends nothing, so the secret stays put.
				Config:          webhookConfig(url, events, 3, ""),
				ConfigVariables: webhookVars(third),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "3"),
					checkSigning(third, ""),
				),
			},
			{
				// There's no update for the filter, so a change to it is a new
				// subscription, under the secret the configuration holds.
				Config:          webhookConfig(url, events[:1], 3, ""),
				ConfigVariables: webhookVars(third),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", differentFrom(&id)),
					recordTestCheckResourceAttr(webhookAddr, "event_types.#", "1"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "1"),
					checkSigning(third, ""),
				),
			},
			{Config: webhookConfig(url, events[:1], 3, ""), ConfigVariables: webhookVars(third), PlanOnly: true},
		},
	})
	testAccWebhookImportRotated(t)
}

// A configuration can let go of the secret, which sends nothing and leaves
// the platform signing with it, and take one back later, which is a rotation
// of the same subscription. The filter is left out, which subscribes to every
// event: the platform answers that as an empty list, and the attribute has to
// stay null rather than plan a change to it.
func TestAccWebhook_SubscriptionLetsGoOfItsSecret(t *testing.T) {
	t.Parallel()
	url := webhookURL("secret-later")
	first, second := webhookSecret("held"), webhookSecret("later")
	var id string

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          webhookConfig(url, nil, 1, ""),
				ConfigVariables: webhookVars(first),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(webhookAddr, "event_types"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "1"),
					checkWebhookRow(func(row webhookRow) error {
						if len(row.EventTypes) != 0 {
							return fmt.Errorf("the subscription filters on %v, want every event", row.EventTypes)
						}
						return nil
					}),
					func(s *terraform.State) error {
						id = s.RootModule().Resources[webhookAddr].Primary.ID
						return nil
					},
				),
			},
			{
				// Letting go of the secret sends nothing: the platform keeps
				// signing with it.
				Config: webhookConfig(url, nil, 0, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					resource.TestCheckNoResourceAttr(webhookAddr, "secret_wo_version"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "1"),
					checkSigning(first, ""),
				),
			},
			{Config: webhookConfig(url, nil, 0, ""), PlanOnly: true},
			{
				Config:          webhookConfig(url, nil, 1, ""),
				ConfigVariables: webhookVars(second),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "2"),
					checkSigning(second, first),
					checkNoSecretInState(first, second),
				),
			},
			{Config: webhookConfig(url, nil, 1, ""), ConfigVariables: webhookVars(second), PlanOnly: true},
		},
	})
}

// An import can't know the secret the platform signs with, so a configuration
// that names one plans a single in-place update: the import adopts the
// subscription and the same apply rotates it to the configured secret. The
// subscription and its id are kept, and the plan after it is empty.
func TestAccWebhook_SubscriptionImportThenSecret(t *testing.T) {
	fakeOnly(t, "it reads a webhook subscription's signing secret, which only the fake's store holds")
	t.Parallel()
	url := webhookURL("import-then-secret")
	secret := webhookSecret("adopted")
	adoptedAddr := webhookType + ".adopted"
	var id string
	adopted := strings.Replace(webhookConfig(url, nil, 1, ""), `"test"`, `"adopted"`, 1)
	// OpenTofu doesn't wait for what an import block's identity reads, so
	// var.adopted_id could be read before it's set. The precondition reads it
	// from the resource, which OpenTofu does wait for. The import guide gives
	// the same advice.
	adoptedWaiting := strings.Replace(webhookConfig(url, nil, 1, `  lifecycle {
    precondition {
      condition     = var.adopted_id != ""
      error_message = "adopted_id is empty."
    }
  }
`), `"test"`, `"adopted"`, 1)
	adoption := adoptedWaiting + fmt.Sprintf(`
variable "adopted_id" {
  type = string
}
removed {
  from = %[1]s.test
  lifecycle { destroy = false }
}
import {
  to = %[1]s.adopted
  identity = {
    id = var.adopted_id
  }
}
`, webhookType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				// Made under a secret this configuration doesn't hold, as
				// another tool would have made it.
				Config: webhookConfigFixedSecret(url, nil, "made-elsewhere"),
				Check: func(s *terraform.State) error {
					id = s.RootModule().Resources[webhookAddr].Primary.ID
					return nil
				},
			},
			{
				Config: adoption,
				ConfigVariables: config.Variables{
					"adopted_id":     lazyString{&id},
					"webhook_secret": config.StringVariable(secret),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(adoptedAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(adoptedAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(adoptedAddr, "secret_version", "2"),
					func(*terraform.State) error {
						row, err := readWebhookRow(id)
						if err != nil {
							return err
						}
						if row.SigningSecret != secret {
							return fmt.Errorf("the adopted subscription doesn't sign with the configured secret")
						}
						return nil
					},
					checkNoSecretInState(secret),
				),
			},
			{Config: adopted, ConfigVariables: webhookVars(secret), PlanOnly: true},
		},
	})
}

// Every value the contract refuses is refused at plan time, naming the
// attribute, before anything is sent.
func TestAccWebhook_SubscriptionRefusesAtPlan(t *testing.T) {
	t.Parallel()
	url := webhookURL("refused")
	secret := webhookSecret("refused")
	for name, c := range map[string]struct {
		config string
		vars   config.Variables
		want   *regexp.Regexp
	}{
		"a scheme other than http or https": {
			webhookConfig("ftp://acc-hooks.example.test/x", nil, 0, ""), nil, regexp.MustCompile(`http`),
		},
		"a relative url": {
			webhookConfig("/hooks/x", nil, 0, ""), nil, regexp.MustCompile(`absolute`),
		},
		"credentials in the url": {
			webhookConfig("https://user:pass@acc-hooks.example.test/x", nil, 0, ""), nil, regexp.MustCompile(`password`),
		},
		"an empty filter": {
			webhookConfig(url, []string{}, 0, ""), nil, regexp.MustCompile(`every event`),
		},
		"a secret shorter than 32 characters": {
			webhookConfig(url, nil, 1, ""), webhookVars("too-short"), regexp.MustCompile(`32`),
		},
		"a secret with no version": {
			string(hclwrite.Format([]byte(strings.Replace(webhookConfig(url, nil, 1, ""),
				"  secret_wo_version = 1\n", "", 1)))),
			webhookVars(secret), regexp.MustCompile(`secret_wo_version`),
		},
	} {
		t.Run(name, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				Steps: []resource.TestStep{{
					Config:          c.config,
					ConfigVariables: c.vars,
					PlanOnly:        true,
					ExpectError:     c.want,
				}},
			})
		})
	}
}

// The version can come from a variable. Terraform checks a configuration with
// every variable unknown before it plans, so refusing an unknown version there
// refused every variable, which the error itself said was fine.
func TestAccWebhook_SubscriptionVersionFromVariable(t *testing.T) {
	t.Parallel()
	url := webhookURL("version-variable")
	first, second := webhookSecret("var-first"), webhookSecret("var-second")
	cfg := strings.Replace(webhookConfig(url, nil, 1, ""), "secret_wo_version = 1", "secret_wo_version = var.secret_version", 1) +
		"\nvariable \"secret_version\" {\n  type = number\n}\n"
	vars := func(secret string, version int) config.Variables {
		v := webhookVars(secret)
		v["secret_version"] = config.IntegerVariable(version)
		return v
	}
	var id string

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          cfg,
				ConfigVariables: vars(first, 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(webhookAddr, "secret_wo_version", "1"),
					checkSigning(first, ""),
					func(s *terraform.State) error {
						id = s.RootModule().Resources[webhookAddr].Primary.ID
						return nil
					},
				),
			},
			{
				Config:          cfg,
				ConfigVariables: vars(second, 2),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(webhookAddr, "secret_wo_version", "2"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "2"),
					checkSigning(second, first),
					checkNoSecretInState(first, second),
				),
			},
			{Config: cfg, ConfigVariables: vars(second, 2), PlanOnly: true},
		},
	})
}

// A version only the apply works out plans, on a create and on an update,
// and the apply rotates only if the version it works out differs from the one
// in state. Changing `rotation_overlap` beside it makes the apply an update
// even when the version works out the same.
func TestAccWebhook_SubscriptionVersionUnknownAtPlan(t *testing.T) {
	t.Parallel()
	url := webhookURL("version-unknown")
	first, second := webhookSecret("unknown-first"), webhookSecret("unknown-second")
	// The version is unknown at plan while terraform_data.<name> is still to
	// be made, and works out as version at apply.
	unknown := func(name string, version int, extra string) string {
		return strings.Replace(webhookConfig(url, nil, 1, extra), "secret_wo_version = 1",
			fmt.Sprintf("secret_wo_version = length(terraform_data.%s.id) > 0 ? %d : 0", name, version), 1) +
			fmt.Sprintf("\nresource \"terraform_data\" %q {}\n", name)
	}
	var id string

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          unknown("create", 1, ""),
				ConfigVariables: webhookVars(first),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(webhookAddr, "secret_wo_version", "1"),
					checkSigning(first, ""),
					func(s *terraform.State) error {
						id = s.RootModule().Resources[webhookAddr].Primary.ID
						return nil
					},
				),
			},
			{
				// Worked out as the version in state: no rotation.
				Config:          unknown("same", 1, "  rotation_overlap = false\n"),
				ConfigVariables: webhookVars(second),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue(webhookAddr, tfjsonpath.New("secret_wo_version")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "1"),
					checkSigning(first, ""),
				),
			},
			{
				// Worked out as a new version: one rotation.
				Config:          unknown("new", 2, "  rotation_overlap = false\n"),
				ConfigVariables: webhookVars(second),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue(webhookAddr, tfjsonpath.New("secret_wo_version")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", sameAs(&id)),
					recordTestCheckResourceAttr(webhookAddr, "secret_wo_version", "2"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "2"),
					checkSigning(second, ""),
				),
			},
		},
	})
}

// Both read-only forms: one subscription by id, with the delivery health the
// resource leaves out, and the list, narrowed to one endpoint.
func TestAccWebhook_SubscriptionDataSources(t *testing.T) {
	t.Parallel()
	url := webhookURL("read-only")
	events := []string{"io.k0rdent.cluster.ready.v1"}
	config := webhookConfig(url, events, 1, "") + fmt.Sprintf(`
data %[1]q "one" {
  id = %[3]s.test.id
}

data %[2]q "endpoint" {
  url        = %[3]s.test.url
  depends_on = [%[3]s.test]
}

data %[2]q "all" {
  depends_on = [%[3]s.test]
}
`, webhookDataType, webhooksDataType, webhookType)
	one, byURL, all := "data."+webhookDataType+".one", "data."+webhooksDataType+".endpoint", "data."+webhooksDataType+".all"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{{
			Config:          config,
			ConfigVariables: webhookVars(webhookSecret("data")),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttrPair(one, "id", webhookAddr, "id"),
				recordTestCheckResourceAttr(one, "url", url),
				recordTestCheckResourceAttr(one, "event_types.#", "1"),
				recordTestCheckResourceAttr(one, "secret_version", "1"),
				recordTestCheckResourceAttr(one, "is_active", "true"),
				resource.TestCheckNoResourceAttr(one, "disabled_at"),
				recordTestCheckResourceAttr(one, "consecutive_failures", "0"),
				resource.TestCheckNoResourceAttr(one, "failing_since"),
				recordTestCheckResourceAttr(byURL, "subscriptions.#", "1"),
				recordTestCheckResourceAttrPair(byURL, "subscriptions.0.id", webhookAddr, "id"),
				recordTestCheckResourceAttr(byURL, "subscriptions.0.url", url),
				resource.TestMatchResourceAttr(all, "subscriptions.#", regexp.MustCompile(`^[1-9][0-9]*$`)),
			),
		}},
	})
}

// webhookDeliveryHistory, in a subscription's URL, makes the fake give it a
// delivery history of five, newest first: queued, failed with a retry due,
// failed and dead-lettered, then delivered twice. Every one has a
// `next_attempt_at`, as the platform stores it. The fake sends no events, so
// nothing else has one.
const webhookDeliveryHistory = "fake-delivery-history"

// A subscription's delivery history: the newest `limit`, read across the
// fake's pages of two, and the failed ones among them, under a secret that
// reaches no delivery. `next_attempt_at` is reported only on the delivery
// with a retry scheduled.
func TestAccWebhook_DeliveriesDataSource(t *testing.T) {
	t.Parallel()
	secret := webhookSecret("deliveries")
	config := webhookConfig(webhookURL("deliveries-"+webhookDeliveryHistory), nil, 1, "") + fmt.Sprintf(`
data %[1]q "newest" {
  subscription_id = %[2]s.test.id
  limit           = 3
}

data %[1]q "failed" {
  subscription_id = %[2]s.test.id
  status          = "failed"
}

data %[1]q "delivered" {
  subscription_id = %[2]s.test.id
  status          = "delivered"
}
`, webhookDeliveriesDataType, webhookType)
	newest, failed := "data."+webhookDeliveriesDataType+".newest", "data."+webhookDeliveriesDataType+".failed"
	delivered := "data." + webhookDeliveriesDataType + ".delivered"

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          config,
				ConfigVariables: webhookVars(secret),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(newest, "deliveries.#", "3"),
					recordTestCheckResourceAttr(newest, "deliveries.0.status", "queued"),
					recordTestCheckResourceAttr(newest, "deliveries.0.attempts", "0"),
					resource.TestCheckNoResourceAttr(newest, "deliveries.0.response_code"),
					resource.TestCheckNoResourceAttr(newest, "deliveries.0.settled_at"),
					resource.TestCheckNoResourceAttr(newest, "deliveries.0.next_attempt_at"),
					recordTestCheckResourceAttr(newest, "deliveries.1.status", "failed"),
					recordTestCheckResourceAttr(newest, "deliveries.1.response_code", "503"),
					recordTestCheckResourceAttr(newest, "deliveries.1.retry_scheduled", "true"),
					recordTestCheckResourceAttrSet(newest, "deliveries.1.next_attempt_at"),
					recordTestCheckResourceAttr(newest, "deliveries.2.status", "failed"),
					recordTestCheckResourceAttr(newest, "deliveries.2.retry_scheduled", "false"),
					recordTestCheckResourceAttr(newest, "deliveries.2.last_error", "dial tcp: connection refused"),
					recordTestCheckResourceAttrSet(newest, "deliveries.2.settled_at"),
					resource.TestCheckNoResourceAttr(newest, "deliveries.2.next_attempt_at"),
					// Of the default 50, which the fake's five fall inside.
					recordTestCheckResourceAttr(failed, "deliveries.#", "2"),
					recordTestCheckResourceAttrPair(failed, "deliveries.0.id", newest, "deliveries.1.id"),
					recordTestCheckResourceAttrPair(failed, "deliveries.1.id", newest, "deliveries.2.id"),
					recordTestCheckResourceAttr(delivered, "deliveries.#", "2"),
					resource.TestCheckNoResourceAttr(delivered, "deliveries.0.next_attempt_at"),
					resource.TestCheckNoResourceAttr(delivered, "deliveries.1.next_attempt_at"),
					checkNoSecretInState(secret),
				),
			},
			{
				// The id has to be one the organization has: the operation
				// would answer an empty page for any other.
				Config: config + fmt.Sprintf(`
data %q "missing" {
  subscription_id = "0f8fad5b-d9cb-469f-a165-70867728950e"
}
`, webhookDeliveriesDataType),
				ConfigVariables: webhookVars(secret),
				ExpectError:     regexp.MustCompile(`No such webhook subscription`),
			},
		},
	})
}

// A subscription somebody deleted outside Terraform reads as gone, and the
// next plan makes it again rather than failing.
func TestAccWebhook_SubscriptionDeletedOutsideTerraform(t *testing.T) {
	t.Parallel()
	config := webhookConfig(webhookURL("deleted-outside"), nil, 1, "")
	vars := webhookVars(webhookSecret("outside"))
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{Config: config, ConfigVariables: vars},
			{
				PreConfig: func() {
					if err := deleteWebhookOutOfBand(t); err != nil {
						t.Fatal(err)
					}
				},
				Config:             config,
				ConfigVariables:    vars,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// deleteWebhookOutOfBand deletes every subscription to the deleted-outside
// endpoint through the API, as another tool would.
func deleteWebhookOutOfBand(t *testing.T) error {
	t.Helper()
	token, err := mintFakeToken()
	if err != nil {
		return err
	}
	status, body, err := getFake("/v1/regions/global/notifications/webhooks", token)
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("listing subscriptions answered %d: %v", status, err)
	}
	var list struct {
		Subscriptions []webhookRow `json:"subscriptions"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return err
	}
	for _, s := range list.Subscriptions {
		if s.URL != webhookURL("deleted-outside") {
			continue
		}
		req, err := http.NewRequest(http.MethodDelete, endpoint+"/v1/regions/global/notifications/webhooks/"+s.ID, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := harnessHTTP.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("deleting %s answered %s", s.ID, resp.Status)
		}
	}
	return nil
}

// disableWebhookOutOfBand turns a subscription off the way the platform's
// delivery worker does after sustained failure. No API route does that, so
// it's the fake's harness route, behind the owner token.
func disableWebhookOutOfBand(id string) error {
	req, err := http.NewRequest(http.MethodPost, endpoint+"/_harness/webhooks/"+id+"/disable", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+fakeOwnerToken)
	resp, err := harnessHTTP.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("turning %s off answered %s", id, resp.Status)
	}
	return nil
}

// A subscription the platform turned off is never delivered to again, and the
// contract's only way back is a delete and a create. So the plan after the
// refresh that reads it off replaces it, and the plan before, while it's on,
// is empty. The apply leaves a new subscription, on, and nothing to plan.
func TestAccWebhook_SubscriptionTurnedOffIsReplaced(t *testing.T) {
	fakeOnly(t, "it turns a webhook subscription off through the fake's harness")
	t.Parallel()
	config := webhookConfig(webhookURL("turned-off"), nil, 1, "")
	vars := webhookVars(webhookSecret("turned-off"))
	var id string

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkWebhookGone,
		Steps: []resource.TestStep{
			{
				Config:          config,
				ConfigVariables: vars,
				Check: func(s *terraform.State) error {
					id = s.RootModule().Resources[webhookAddr].Primary.ID
					return nil
				},
			},
			{Config: config, ConfigVariables: vars, PlanOnly: true},
			{
				PreConfig: func() {
					if err := disableWebhookOutOfBand(id); err != nil {
						t.Fatal(err)
					}
				},
				Config:          config,
				ConfigVariables: vars,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(webhookAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrWith(webhookAddr, "id", differentFrom(&id)),
					recordTestCheckResourceAttr(webhookAddr, "is_active", "true"),
					recordTestCheckResourceAttr(webhookAddr, "secret_version", "1"),
				),
			},
			{Config: config, ConfigVariables: vars, PlanOnly: true},
		},
	})
}

func TestAccWebhook_PendingCreateRetryKeepsAcceptedID(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hides an accepted subscription from one list response")
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	tr := newLifecycleTrace(t, "pending-webhook-create")
	var posts atomic.Int64
	var posted, hidden atomic.Bool
	tr.setIntercept(func(r *http.Request) func(http.ResponseWriter, *http.Request) {
		if r.URL.Path != "/v1/regions/global/notifications/webhooks" {
			return nil
		}
		if r.Method == http.MethodPost {
			posts.Add(1)
			posted.Store(true)
		}
		if r.Method == http.MethodGet && posted.Load() && !hidden.Swap(true) {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if _, writeErr := w.Write([]byte(`{"subscriptions":[]}`)); writeErr != nil {
					t.Errorf("writing test response: %v", writeErr)
				}
			}
		}
		return nil
	})
	c := tr.c
	c.write(webhookConfigFixedSecret(webhookURL("pending-create-cli"), nil, "pending-create-cli"))
	out, ok := c.run("apply", "-auto-approve")
	if !ok {
		t.Fatalf("the accepted pending create failed:\n%s", out)
	}
	t.Cleanup(func() {
		if cleanupOut, destroyed := c.run("destroy", "-auto-approve"); !destroyed {
			t.Errorf("cleanup destroy failed:\n%s", cleanupOut)
		}
	})
	shown, ok := c.run("state", "show", webhookAddr)
	if !ok {
		t.Fatalf("reading the accepted id failed:\n%s", shown)
	}
	id := regexp.MustCompile(`(?m)^\s+id\s+=\s+"([0-9a-f-]{36})"`).FindStringSubmatch(shown)
	if id == nil {
		t.Fatalf("no accepted id in state:\n%s", shown)
	}
	out, ok = c.run("plan", "-detailed-exitcode")
	if !ok || !strings.Contains(out, "No changes.") {
		t.Fatalf("the next plan did not preserve accepted id %s:\n%s", id[1], out)
	}
	if got := posts.Load(); got != 1 {
		t.Fatalf("the next plan sent %d creates, want 1", got)
	}
}

func TestAccWebhook_RecoveredCreateRetryKeepsAcceptedID(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes an accepted create reply and delays listing the subscription")
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const collection = "/v1/regions/global/notifications/webhooks"
	tr := newLifecycleTrace(t, "recovered-webhook-create")
	var posts atomic.Int64
	var visible atomic.Bool
	tr.setEdit(func(resp *http.Response) error {
		if resp.Request.URL.Path != collection || resp.Request.Method != http.MethodPost || resp.StatusCode != http.StatusCreated {
			return nil
		}
		posts.Add(1)
		body := resp.Body
		defer body.Close()
		var row map[string]any
		if err := json.NewDecoder(body).Decode(&row); err != nil {
			return err
		}
		return rewriteResponse(resp, http.StatusCreated, map[string]any{"id": row["id"], "created_at": "unreadable"})
	})
	tr.setIntercept(func(req *http.Request) func(http.ResponseWriter, *http.Request) {
		if req.URL.Path != collection || req.Method != http.MethodGet || posts.Load() == 0 || visible.Load() {
			return nil
		}
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"subscriptions":[]}`)); err != nil {
				t.Error(err)
			}
		}
	})
	c := tr.c
	c.write(webhookConfigFixedSecret(webhookURL("recovered-create-cli"), nil, "recovered-create-cli"))
	c.destroyOnCleanup()
	t.Cleanup(func() { visible.Store(true) })

	out, ok := c.run("apply", "-auto-approve")
	if !ok {
		t.Errorf("the accepted create failed:\n%s", out)
	} else {
		instance := c.cliInstance(webhookAddr)
		pending := c.privateState(webhookAddr)["webhook_pending_create"]
		if id := instance.Attributes.ID; id == "" || string(pending) != fmt.Sprintf("%q", id) {
			t.Errorf("state id = %q and pending id = %s", id, pending)
		}
	}
	out, ok = c.run("apply", "-auto-approve")
	if got := posts.Load(); got != 1 {
		t.Errorf("the two applies sent %d accepted creates, want 1", got)
	}
	if !ok || !strings.Contains(out, "No changes.") {
		t.Errorf("the next apply did not keep the accepted subscription:\n%s", out)
	}
}

// The same through the CLI, which is the only place the plan's warning shows:
// a test step can't see warnings. The plan says the platform turned the
// subscription off and that the replacement gets a new id, the apply replaces
// it, and the plan after is empty. A subscription whose configuration has no
// secret can't be replaced into a working one, so its plan only warns.
func TestAccWebhook_SubscriptionTurnedOffPlanWarns(t *testing.T) {
	fakeOnly(t, "it turns a webhook subscription off through the fake's harness")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	c := newCLIRun(t)
	addr := webhookType + ".test"
	url := webhookURL("turned-off-cli")
	stateID := func() string {
		t.Helper()
		shown, ok := c.run("state", "show", addr)
		m := regexp.MustCompile(`(?m)^\s+id\s+=\s+"([0-9a-f-]{36})"`).FindStringSubmatch(shown)
		if !ok || m == nil {
			t.Fatalf("no id in state:\n%s", shown)
		}
		return m[1]
	}

	c.write(webhookConfigFixedSecret(url, nil, "turned-off-cli"))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the create failed:\n%s", out)
	}
	t.Cleanup(func() {
		if gone, destroyed := c.run("destroy", "-auto-approve"); !destroyed {
			t.Errorf("cleanup destroy failed:\n%s", gone)
		}
	})
	out, _ := c.run("plan", "-detailed-exitcode")
	mustSay(t, "the plan while it's on", out, "No changes.")

	first := stateID()
	if err := disableWebhookOutOfBand(first); err != nil {
		t.Fatal(err)
	}
	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan after the platform turned it off failed:\n%s", out)
	}
	forces := "is_active = false -> (known after apply) # forces replacement"
	if underOpenTofu(t) {
		// OpenTofu marks the attribute on both sides of the arrow.
		forces = "is_active = false # forces replacement -> (known after apply) # forces replacement"
	}
	mustSay(t, "the plan after it's off", out, "must be replaced", forces,
		"1 to add, 0 to change, 1 to destroy",
		"Warning: The platform turned this subscription off, so it's replaced",
		"Subscription "+first+" gets no more events", "deliveries to your `url` kept failing",
		"can only be deleted and created again", "the subscription gets a new id",
		"Fix the server that receives the events first, or the new subscription gets turned off too")
	out, ok = c.run("apply", "-auto-approve")
	if !ok {
		t.Fatalf("the replacing apply failed:\n%s", out)
	}
	mustSay(t, "the replacing apply", out, "1 added, 0 changed, 1 destroyed")
	if shown, _ := c.run("state", "show", addr); !regexp.MustCompile(`is_active\s+=\s+true`).MatchString(shown) {
		t.Errorf("the new subscription isn't on in state:\n%s", shown)
	}
	second := stateID()
	if second == first {
		t.Errorf("the replacement kept id %s", first)
	}
	out, _ = c.run("plan", "-detailed-exitcode")
	mustSay(t, "the plan after the replacement", out, "No changes.")

	// Letting go of the secret sends nothing. Turned off then, there's nothing
	// to replace it with, so the plan stays empty and says what's missing.
	c.write(webhookConfig(url, nil, 0, ""))
	if out, ok = c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("letting go of the secret failed:\n%s", out)
	}
	if err := disableWebhookOutOfBand(second); err != nil {
		t.Fatal(err)
	}
	out, _ = c.run("plan", "-detailed-exitcode")
	mustSay(t, "the plan with no secret", out, "No changes.", "Warning: The platform turned this subscription off",
		"deliveries to your `url` kept failing", "this configuration sets no `secret_wo`, so nothing is planned")
	// A refresh records when the platform turned it off, and so does an
	// import of the subscription turned off.
	if out, ok = c.run("apply", "-refresh-only", "-auto-approve"); !ok {
		t.Fatalf("the refresh failed:\n%s", out)
	}
	disabledAt := regexp.MustCompile(`disabled_at\s+=\s+"20\d\d-`)
	if shown, _ := c.run("state", "show", addr); !disabledAt.MatchString(shown) {
		t.Errorf("state doesn't say when the subscription was turned off:\n%s", shown)
	}
	c.must("state", "rm", addr)
	if out, ok = c.run("import", addr, second); !ok {
		t.Fatalf("the import of the subscription turned off failed:\n%s", out)
	}
	if shown, _ := c.run("state", "show", addr); !disabledAt.MatchString(shown) {
		t.Errorf("the import doesn't say when the subscription was turned off:\n%s", shown)
	}
	// The plan from what the import read keeps it.
	out, _ = c.run("plan", "-refresh=false", "-detailed-exitcode")
	mustSay(t, "the plan after the import", out, "No changes.")
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sameAs and differentFrom compare an attribute with a value an earlier step
// recorded.
func sameAs(want *string) resource.CheckResourceAttrWithFunc {
	return func(got string) error {
		if got != *want {
			return fmt.Errorf("%q changed to %q, so this was a new subscription", *want, got)
		}
		return nil
	}
}

func differentFrom(old *string) resource.CheckResourceAttrWithFunc {
	return func(got string) error {
		if got == *old {
			return fmt.Errorf("still %q, so nothing was replaced", got)
		}
		return nil
	}
}

// lazyString is a configuration variable whose value is read when the step
// runs rather than when the steps are built, for an id an earlier step learned.
type lazyString struct{ value *string }

func (v lazyString) MarshalJSON() ([]byte, error) { return json.Marshal(*v.value) }

func TestAccWebhook_ListBadRequest(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the fake refuses a subscription list without a reason")
	c := newCLIRun(t)
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/global/notifications/webhooks" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		if _, err := w.Write([]byte(`{"error":{"code":400,"message":"list refused","requestId":"req-list"}}`)); err != nil {
			t.Errorf("writing test response: %v", err)
		}
		return true
	})
	c.write(fmt.Sprintf(`data %q "all" {}`, webhooksDataType))
	out, code := c.runCode("plan")
	message := strings.Join(strings.Fields(out), " ")
	if code != 1 || !strings.Contains(message, "list refused") || !strings.Contains(message, "account") ||
		!strings.Contains(message, "report the request ID") || strings.Contains(message, "resource ID") {
		t.Fatalf("wanted account guidance for the rejected list, got exit %d:\n%s", code, out)
	}
}
