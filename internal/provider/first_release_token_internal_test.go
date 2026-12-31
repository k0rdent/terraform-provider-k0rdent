package provider

import (
	"regexp"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// Without `create_token`, v0.1.0 generated a token and tagged the object with
// it. Recovery instructions must offer an option for users who
// don't know that token.

// madeWithToken is an object that an earlier run made with a token and lost.
// The configuration has another `create_token` now.
type madeWithToken struct {
	name, kind string
	had, now   map[string]any
}

// tokenChanges describes how the names in the two runs differ or match. The
// API permits only one peering per direction, so a different name doesn't
// avoid a conflict.
func tokenChanges() []madeWithToken {
	var out []madeWithToken
	for _, kind := range []string{
		ownership.Cluster, ownership.Network, ownership.Subnet, ownership.SecurityGroup, ownership.VPCPeering,
	} {
		out = append(out, madeWithToken{name: kind + "/the same id", kind: kind})
	}
	made := map[string]any{"id": "tf-00000000000000a1"}
	return append(out,
		madeWithToken{name: ownership.VPCPeering + "/a made-up id, now another", kind: ownership.VPCPeering, had: made},
		madeWithToken{name: ownership.VPCPeering + "/a made-up id, now a derived one", kind: ownership.VPCPeering,
			had: made, now: map[string]any{"id": nil}},
		madeWithToken{name: ownership.VPCPeering + "/a configured id, now a derived one", kind: ownership.VPCPeering,
			now: map[string]any{"id": nil}},
	)
}

func (c madeWithToken) lost(t *testing.T, token string) *ownedWorld {
	t.Helper()
	w := start(t, c.kind, ownership.NoRow, ownership.Absent, ownership.TokenProof)
	had := map[string]any{createTokenAttribute: token}
	for name, v := range c.had {
		had[name] = v
	}
	w.losesState(had, c.now)
	if c.kind == ownership.VPCPeering {
		w.p.conflicts = w.sameDirection
	}
	if got := w.tags()[createTokenTag()]; got != token {
		t.Fatalf("the platform starts with the token %v, want %q", got, token)
	}
	return w
}

// sameDirection refuses a second peering to the same remote VPC, which the API
// does and the fake doesn't.
func (w *ownedWorld) sameDirection(body map[string]any) string {
	for _, o := range w.liveObjects() {
		if o["remoteVpc"] == body["remoteVpc"] {
			return "CONFLICT_DIRECTION"
		}
	}
	return ""
}

// runs applies on the CLI if the world has one, and on the model otherwise.
func (w *ownedWorld) runs() coreRun {
	w.t.Helper()
	if w.cli == "" {
		return w.apply()
	}
	done := w.onTheCLI().apply(w.t.Context(), w.row)
	w.row = done.row
	return done
}

// refusedOver checks that the apply was refused and changed nothing, and
// returns what the plan and the apply said.
func (w *ownedWorld) refusedOver() map[string]string {
	w.t.Helper()
	done := w.runs()
	if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
		w.t.Fatalf("want a refusal of the apply alone and no row, got %q %q and %+v", done.planErrs, done.applyErrs, done.row)
	}
	if n := len(w.liveObjects()); n != 1 {
		w.t.Fatalf("the platform has %d objects, want the one from before", n)
	}
	w.keeps(w.uid)
	return map[string]string{"plan": strings.Join(done.planWarns, "\n"), "apply": strings.Join(done.applyErrs, "\n")}
}

var (
	idLine     = regexp.MustCompile(`(?m)^ {4}id += "([^"]+)"$`)
	adoptLines = regexp.MustCompile(`(?m)^ {4}adopt_uid = "([^"]+)"$`)
)

// checkFirstReleaseToken tests the recovery instructions using the
// configuration lines from the message.
func (c madeWithToken) checkFirstReleaseToken(w *ownedWorld) {
	w.t.Helper()
	var id, uid string
	for when, text := range w.refusedOver() {
		ids, uids := idLine.FindAllStringSubmatch(text, -1), adoptLines.FindAllStringSubmatch(text, -1)
		if len(ids) == 0 || len(uids) == 0 || !strings.Contains(text, "remove `create_token`") {
			w.t.Fatalf("the %s doesn't say how to take the object over:\n%s", when, text)
		}
		if strings.Contains(text, "`adopt_uid` doesn't help") {
			w.t.Errorf("the %s also says that `adopt_uid` doesn't help:\n%s", when, text)
		}
		id, uid = ids[0][1], uids[0][1]
		if id != w.at || uid != w.uid {
			w.t.Errorf("the %s names %q with UID %q, want %q with %q", when, id, uid, w.at, w.uid)
		}
	}
	delete(w.config, createTokenAttribute)
	w.set(map[string]any{"id": id, adoptUIDAttribute: uid})
	w.p.forget()
	for _, step := range []string{"the takeover", "the next apply"} {
		done := w.runs()
		if done.failed() || w.sent() != "" || w.row == nil || w.row.tainted || w.boundTo(w.row) != w.uid {
			w.t.Fatalf("%s sent %q and left %+v: %q %q", step, w.sent(), w.row, done.planErrs, done.applyErrs)
		}
		if step == "the next apply" && done.action != coreNoOp {
			w.t.Errorf("%s plans %q", step, done.action)
		}
	}
	w.keeps(w.uid)
	w.set(map[string]any{createTokenAttribute: "set-again"})
	if done := w.runs(); done.failed() || w.boundTo(w.row) != w.uid {
		w.t.Errorf("setting `create_token` again: %q %q", done.planErrs, done.applyErrs)
	}
	w.keeps(w.uid)
}

func TestATokenOfTheFirstReleaseIsNotAskedFor(t *testing.T) {
	t.Parallel()
	for _, c := range tokenChanges() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.checkFirstReleaseToken(c.lost(t, firstReleaseToken))
		})
	}
}

// The same goes for a token that this version makes up. Nobody has seen it.
func TestAMadeUpTokenIsNotAskedFor(t *testing.T) {
	t.Parallel()
	for _, c := range tokenChanges() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.checkFirstReleaseToken(c.lost(t, randomTokenPrefix+firstReleaseToken))
		})
	}
}

func TestAccOwnership_AMadeUpTokenIsNotAskedFor(t *testing.T) {
	cli := cliUnderTest(t)
	for _, c := range tokenChanges() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := c.lost(t, randomTokenPrefix+firstReleaseToken)
			w.cli = cli
			c.checkFirstReleaseToken(w)
		})
	}
}

func TestAccOwnership_ATokenOfTheFirstReleaseIsNotAskedFor(t *testing.T) {
	cli := cliUnderTest(t)
	for _, c := range tokenChanges() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := c.lost(t, firstReleaseToken)
			w.cli = cli
			c.checkFirstReleaseToken(w)
		})
	}
}

// TestATokenThatSomebodySetIsAskedFor checks that the diagnostic asks for the
// matching token. Setting `adopt_uid` can't override a conflicting token.
func TestATokenThatSomebodySetIsAskedFor(t *testing.T) {
	t.Parallel()
	for _, c := range tokenChanges() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := c.lost(t, foreignToken)
			for when, text := range w.refusedOver() {
				containsAll(t, "the "+when, text, "Set `create_token` back", "`adopt_uid` doesn't help")
				if adoptLines.MatchString(text) || strings.Contains(text, "remove `create_token`") {
					t.Errorf("the %s says how to get around the token:\n%s", when, text)
				}
			}
			w.set(map[string]any{adoptUIDAttribute: w.uid})
			w.refusedOver()
		})
	}
}

// Without a UID there's no `adopt_uid` line to give.
func TestTheAdviceNeedsAUID(t *testing.T) {
	t.Parallel()
	for _, token := range []string{firstReleaseToken, randomTokenPrefix + firstReleaseToken} {
		if text := otherTokenAdvice("thing-1", "", token); strings.Contains(text, "adopt_uid =") {
			t.Errorf("the advice has a line without a UID:\n%s", text)
		}
	}
}
