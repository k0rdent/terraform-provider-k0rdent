//go:build unix

package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// uncheckedKinds is one configuration with every resource kind in a module of
// its own, so one plan covers them all.
type uncheckedKinds struct {
	*cliRun
	signIn *signIn
	kinds  []taintedKind
}

func newUncheckedKinds(t *testing.T, prefix string, kinds func(taintedKind) bool) *uncheckedKinds {
	t.Helper()
	fakeOnly(t, "it holds back the answers of the token address")
	c := newCLIRun(t)
	u := &uncheckedKinds{cliRun: c, signIn: newSignIn(t, c)}
	for _, k := range taintedKinds(prefix) {
		if kinds == nil || kinds(k) {
			u.kinds = append(u.kinds, k)
		}
	}
	return u
}

func (u *uncheckedKinds) address(k taintedKind) string {
	return "module." + shortKind(k.typ) + "." + k.typ + ".test"
}

// writeKinds writes each kind's prerequisites and what edit makes of its own block.
func (u *uncheckedKinds) writeKinds(edit func(k taintedKind, block string) string) {
	u.t.Helper()
	root := ""
	main := filepath.Join(u.dir, "main.tf")
	for _, k := range u.kinds {
		at := strings.LastIndex(k.config, "\nresource \"") + 1
		u.write(k.config[:at] + edit(k, k.config[at:]))
		dir := filepath.Join(u.dir, shortKind(k.typ))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			u.t.Fatal(err)
		}
		if err := os.Rename(main, filepath.Join(dir, "main.tf")); err != nil {
			u.t.Fatal(err)
		}
		root += fmt.Sprintf("module %q {\n  source = %q\n}\n", shortKind(k.typ), "./"+shortKind(k.typ))
	}
	u.write(root)
	u.must("get")
}

func (u *uncheckedKinds) uid(path string) string {
	u.t.Helper()
	if path == "" {
		return ""
	}
	status, _, err := readFake(path)
	if err != nil {
		u.t.Fatal(err)
	}
	if status == http.StatusNotFound {
		return "gone"
	}
	return fakeUID(u.t, path)
}

func (u *uncheckedKinds) uids(suffix string) map[string]string {
	u.t.Helper()
	uids := map[string]string{}
	for _, k := range u.kinds {
		if k.path != "" {
			uids[shortKind(k.typ)] = u.uid(k.path + suffix)
		}
	}
	return uids
}

// approve runs an apply whose sign-in is refused for the plan, and answers again
// once Terraform asks for the approval.
func (u *uncheckedKinds) approve(args ...string) (string, bool) {
	u.t.Helper()
	cmd := u.command(append([]string{"apply", "-input=true", "-no-color"}, args...)...)
	cmd.Env = append(cmd.Env, "TF_INPUT=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		u.t.Fatal(err)
	}
	out := &onPrompt{do: func() {
		u.signIn.refuses.Store(false)
		if _, writeErr := io.WriteString(in, "yes\n"); writeErr != nil {
			u.t.Errorf("approving the apply: %v", writeErr)
		}
	}}
	cmd.Stdout, cmd.Stderr = out, out
	err = cmd.Run()
	u.signIn.refuses.Store(false)
	return out.said.String(), err == nil
}

// onPrompt calls do once, when Terraform asks for a value.
type onPrompt struct {
	said bytes.Buffer
	do   func()
}

func (o *onPrompt) Write(p []byte) (int, error) {
	n, err := o.said.Write(p)
	if o.do != nil && strings.Contains(o.said.String(), "Enter a value:") {
		o.do()
		o.do = nil
	}
	return n, err
}

// uncheckedApply plans without a sign-in and applies with one, either directly
// or from a saved plan.
func (u *uncheckedKinds) uncheckedApply(direct bool) (string, bool) {
	u.t.Helper()
	u.signIn.refuses.Store(true)
	if direct {
		return u.approve("-refresh=false")
	}
	saved := filepath.Join(u.dir, "saved.tfplan")
	planned, ok := u.run("plan", "-refresh=false", "-out="+saved)
	u.signIn.refuses.Store(false)
	if !ok {
		return planned, false
	}
	out, ok := u.run("apply", saved)
	return planned + out, ok
}

var createTokenLine = regexp.MustCompile(`(?m)^  create_token.*\n`)

func takesToken(k taintedKind) bool {
	return k.typ == clusterType || createTokenLine.MatchString(k.config)
}

func withToken(k taintedKind, block, token string) string {
	if !takesToken(k) {
		return block
	}
	return strings.Replace(createTokenLine.ReplaceAllString(block, ""), "{\n", fmt.Sprintf("{\n  create_token = %q\n", token), 1)
}

// The plan couldn't look for an object with the planned ID. The apply has to
// find it, and take over only what the same token made.
func TestAccUncheckedPlan_ExistingObject(t *testing.T) {
	t.Parallel()
	for _, ours := range []bool{false, true} {
		for _, direct := range []bool{false, true} {
			t.Run(fmt.Sprintf("ours=%t/direct=%t", ours, direct), func(t *testing.T) {
				t.Parallel()
				u := newUncheckedKinds(t, "acc-ue-"+strings.NewReplacer("true", "y", "false", "n").Replace(fmt.Sprintf("%t%t", ours, direct)), nil)
				u.writeKinds(func(k taintedKind, block string) string { return withToken(k, block, "token-one") })
				u.destroyOnCleanup()
				u.must("apply", "-auto-approve")
				webhook := u.cliInstance(webhookType + ".test").Attributes.ID
				t.Cleanup(func() {
					deleteFakeFixture(t, webhooksPath+"/"+webhook)
					for _, k := range u.kinds {
						if k.path != "" {
							deleteFakeFixture(t, k.path)
						}
					}
				})
				before := u.uids("")
				for _, k := range u.kinds {
					u.must("state", "rm", u.address(k))
				}
				if !ours {
					u.writeKinds(func(k taintedKind, block string) string { return withToken(k, block, "token-two") })
				}
				out, ok := u.uncheckedApply(direct)
				mustSay(t, "the plan", out, uncheckedPlan)
				if strings.Contains(out, "Provider produced inconsistent final plan") {
					t.Error("the unchecked plan became inconsistent during apply")
				}
				after, held := u.uids(""), strings.Fields(u.must("state", "list"))
				t.Logf("RESULT ours=%t direct=%t ok=%t errors=%q", ours, direct, ok, regexp.MustCompile(`Error: [^\n]*`).FindAllString(out, -1))
				for _, k := range u.kinds {
					kind := shortKind(k.typ)
					inState := slices.Contains(held, u.address(k))
					t.Logf("RESULT %s: same object = %t, in state = %t", kind, before[kind] == after[kind], inState)
					if before[kind] != after[kind] {
						t.Errorf("the %s changed from %s to %s", kind, before[kind], after[kind])
					}
					if k.path != "" && inState != (ours && takesToken(k)) {
						t.Errorf("the %s is in state = %t", kind, inState)
					}
				}
				if t.Failed() {
					t.Log(out)
				}
			})
		}
	}
}

// The plan couldn't tell whether the ID was taken or the pool supported the
// requested size. The apply has to check before it deletes the old object.
func TestAccUncheckedPlan_Replacement(t *testing.T) {
	t.Parallel()
	named := func(k taintedKind) bool { return k.path != "" && k.typ != peeringType }
	for _, how := range []string{"saved", "createfirst", "tainted", "direct"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			u := newUncheckedKinds(t, "acc-ur-"+how[:3], named)
			block := func(k taintedKind, block, id string) string {
				block = regexp.MustCompile(`(?m)^  (create_token|allow_replace) .*\n`).ReplaceAllString(block, "")
				if k.typ != securityGroupType {
					block = strings.Replace(block, "{\n", "{\n  allow_replace = true\n", 1)
				}
				if how == "createfirst" {
					block = strings.TrimSuffix(strings.TrimRight(block, "\n"), "}") + "  lifecycle {\n    create_before_destroy = true\n  }\n}\n"
				}
				if k.typ == subnetType && id != "" {
					return strings.Replace(block, "prefix_length = 24", "prefix_length = 12", 1)
				}
				old := k.path[strings.LastIndex(k.path, "/")+1:]
				return strings.Replace(block, `"`+old+`"`, `"`+old+id+`"`, 1)
			}
			u.writeKinds(func(k taintedKind, b string) string {
				if k.typ == subnetType {
					return block(k, b, "") // Another subnet would hold the network at the destroy.
				}
				return block(k, b, "") + strings.Replace(block(k, b, "-b"), `"test"`, `"other"`, 1)
			})
			u.must("apply", "-auto-approve")
			for _, k := range u.kinds {
				if k.typ != subnetType {
					u.must("state", "rm", strings.TrimSuffix(u.address(k), "test")+"other")
					t.Cleanup(func() { deleteFakeFixture(t, k.path+"-b") })
				}
			}
			before, theirs := u.uids(""), u.uids("-b")
			if how == "tainted" {
				for _, k := range u.kinds {
					u.must("taint", u.address(k))
				}
			}
			u.writeKinds(func(k taintedKind, b string) string { return block(k, b, "-b") })

			out, ok := u.uncheckedApply(how == "direct")
			mustSay(t, "the plan", out, uncheckedPlan)
			refused := regexp.MustCompile(`Error: [^\n]*`).FindAllString(out, -1)
			t.Logf("RESULT %s: ok=%t errors=%q", how, ok, refused)
			if ok || len(refused) != len(u.kinds) {
				t.Errorf("the apply passed = %t with %d refusals, want %d", ok, len(refused), len(u.kinds))
			}
			for kind, uid := range u.uids("") {
				if uid != before[kind] {
					t.Errorf("the %s changed from %s to %s", kind, before[kind], uid)
				}
			}
			if t.Failed() {
				t.Log(out)
			}

			// A plan with a sign-in refuses the size, also for a destroy that refreshes.
			if how == "createfirst" {
				// The size is refused in the plan that Terraform makes during the
				// apply, so the old subnet stays in state as a deposed object.
				// Terraform doesn't delete that one before its network.
				u.run("destroy", "-refresh=false", "-auto-approve")
			}
			u.must("destroy", "-refresh=false", "-auto-approve")
			for kind, uid := range u.uids("") {
				if uid != "gone" {
					t.Errorf("the %s is %s after the destroy", kind, uid)
				}
			}
			for kind, uid := range u.uids("-b") {
				if uid != theirs[kind] {
					t.Errorf("the other %s changed from %s to %s", kind, theirs[kind], uid)
				}
			}
		})
	}
}

// A binding and a webhook subscription have no ID of their own to be refused
// for. The binding replaces the groups on the VPC, and the subscription
// becomes a second one. Only a plan that looked can name what is there.
func TestAccUncheckedPlan_SharedBindingAndWebhook(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	for _, checked := range []bool{false, true} {
		t.Run(fmt.Sprintf("checked=%t", checked), func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("acc-us-%.1t", checked)
			c := newCLIRun(t)
			s := newSignIn(t, c)
			ours := webhookConfigFixedSecret(webhookURL(name), nil, name)
			theirs := strings.Replace(ours, `"test" {`, `"theirs" {`, 1)
			extra := strings.Replace(securityGroupConfig(name+"-extra", false), `"test" {`, `"extra" {`, 1)
			c.write(vpcOwnerConfig(name) + securityGroupConfig(name+"-keep", false) + extra + theirs)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			hook := c.cliInstance(webhookType + ".theirs").Attributes.ID
			c.must("state", "rm", webhookType+".theirs")
			t.Cleanup(func() { deleteFakeFixture(t, webhooksPath+"/"+hook) })
			if err := setClusterVPCGroupsOutOfBand(t, accProject, name, []string{name + "-extra"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := setClusterVPCGroupsOutOfBand(t, accProject, name, []string{}); err != nil {
					t.Error(err)
				}
			})
			before := listedWebhook(t, hook)

			c.write(vpcBindingConfig(name, name+"-keep", true) + extra + ours)
			if !checked {
				s.refuses.Store(true)
			}
			saved := filepath.Join(c.dir, "saved.tfplan")
			plan := c.must("plan", "-refresh=false", "-no-color", "-out="+saved)
			s.refuses.Store(false)
			applied := c.must("apply", "-no-color", saved)
			if checked {
				mustSay(t, "the plan", plan, "Taking over removes entries from security_groups", "already has this URL and event types")
			} else {
				mustSay(t, "the plan", plan, uncheckedPlan, "the security groups that a VPC already has")
			}
			t.Logf("RESULT checked=%t plan warnings %q, apply warnings %q", checked, warningLines(plan), warningLines(applied))

			if now := listedWebhook(t, hook); now != before {
				t.Errorf("the other subscription changed from %s to %s", before, now)
			}
			if id := c.cliInstance(webhookType + ".test").Attributes.ID; id == hook || id == "" {
				t.Errorf("state has subscription %q, want a new one next to %q", id, hook)
			}
			var vpc struct{ SecurityGroups []string }
			readStored(t, projectAPIPath("/networking/vpcs/vpc-"+name), &vpc)
			t.Logf("RESULT checked=%t the VPC holds %q", checked, vpc.SecurityGroups)
			if !slices.Equal(vpc.SecurityGroups, []string{name + "-keep"}) {
				t.Errorf("the VPC holds %q, want the configured group", vpc.SecurityGroups)
			}
		})
	}
}

// listedWebhook is the subscription as the list shows it, the only way to read one.
func listedWebhook(t *testing.T, id string) string {
	t.Helper()
	var list struct{ Subscriptions []json.RawMessage }
	readFakeJSON(t, webhooksPath, &list)
	for _, row := range list.Subscriptions {
		if strings.Contains(string(row), id) {
			return string(row)
		}
	}
	t.Fatalf("subscription %q isn't listed", id)
	return ""
}

func warningLines(out string) []string {
	return regexp.MustCompile(`Warning: [^\n]*`).FindAllString(out, -1)
}
