package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	uncheckedPlan = "Planned without checking the platform"
	// lostRequests is one more than a lookup sends before it gives up, so an
	// outage this long fails the first lookup and not the second.
	lostRequests = 8
)

// signIn stands between a run and the token address. The first silent requests
// get no answer, and the rest are answered after delay. While refuses is set,
// each gets a 401, which isn't retried, so a plan without a token takes seconds.
type signIn struct {
	refuses atomic.Bool
	silent  atomic.Int32
	delay   atomic.Int64
	asked   atomic.Int32
	reads   atomic.Int32
}

func newSignIn(t *testing.T, c *cliRun) *signIn {
	t.Helper()
	s := new(signIn)
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/auth/token") {
			if r.Method == http.MethodGet {
				s.reads.Add(1)
			}
			return false
		}
		s.asked.Add(1)
		if s.refuses.Load() {
			http.Error(w, "refused", http.StatusUnauthorized)
			return true
		}
		if s.silent.Add(-1) >= 0 {
			// The server sees the client leave only once the body is read.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("reading the token request: %v", err)
			}
			<-r.Context().Done()
			return true
		}
		s.silent.Store(0)
		select {
		case <-time.After(time.Duration(s.delay.Load())):
		case <-r.Context().Done():
		}
		return false
	})
	return s
}

func silentSignInConfig(name string, withCluster bool) string {
	config := fmt.Sprintf("resource %q \"other\" {\n  id = %q\n%s}\n", networkType, name+"-other", generatedNetworkFabric)
	if withCluster {
		config += slowObject(clusterType, name, "", "")
	}
	return formatHCL(config)
}

// silentSignInRun has a network that every later step has to leave alone, and
// then a configuration that adds a cluster.
func silentSignInRun(t *testing.T, name string) (*cliRun, *signIn, func()) {
	t.Helper()
	fakeOnly(t, "it holds back the answers of the token address")
	c := newCLIRun(t)
	s := newSignIn(t, c)
	c.write(silentSignInConfig(name, false))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.heldUID(networkType + ".other")
	c.write(silentSignInConfig(name, true))
	return c, s, func() {
		t.Helper()
		if now := c.heldUID(networkType + ".other"); uid == "" || now != uid {
			t.Errorf("the other network is %q in state, want %q", now, uid)
		}
	}
}

// A plan goes on without a lookup that gets no token. It used to say nothing.
func TestAccSilentSignIn_PlanSaysWhatItDidNotCheck(t *testing.T) {
	t.Parallel()
	c, s, otherStays := silentSignInRun(t, "acc-silent-plan")
	saved := filepath.Join(c.dir, "saved.tfplan")

	s.refuses.Store(true)
	out := c.must("plan", "-refresh=false", "-out="+saved)
	mustSay(t, "the plan", out, uncheckedPlan, "1 to add, 0 to change, 0 to destroy")

	s.refuses.Store(false)
	c.must("apply", saved)
	otherStays()
	if out := c.must("plan"); !strings.Contains(out, "No changes") || strings.Contains(out, uncheckedPlan) {
		t.Errorf("the plan after the apply:\n%s", out)
	}
	c.must("destroy", "-auto-approve", "-target="+clusterType+".test")
	otherStays()
}

// A sign-in that answers late still counts, so the plan checks what it always
// checked and says nothing.
func TestAccSilentSignIn_SlowAnswerStillCounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		silent int32
		delay  time.Duration
	}{{"every answer takes 25 seconds", 0, 25 * time.Second}, {"the third request is answered", 2, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, s, otherStays := silentSignInRun(t, "acc-slow-sign-in-"+fmt.Sprint(tc.silent))
			s.silent.Store(tc.silent)
			s.delay.Store(int64(tc.delay))
			before := s.reads.Load()
			out := c.must("plan", "-refresh=false")
			if strings.Contains(out, uncheckedPlan) || s.reads.Load() == before {
				t.Errorf("the plan sent %d reads:\n%s", s.reads.Load()-before, out)
			}
			s.delay.Store(0)
			otherStays()
		})
	}
}

// Terraform fails an apply whose new plan leaves out a value of the checked one.
// These plans hold values that come from a lookup, so each lookup has to wait
// out every retry, also after an earlier one failed.
func TestAccSilentSignIn_ApplyFindsWhatThePlanFound(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	token := "  create_token = \"shrink\"\n"
	for _, tc := range []struct {
		name   string
		before func(name string) string
		after  func(name string) string
		forget string
	}{
		{"pool-labels", nil, func(name string) string { return poolMetadataConfig(name, "acceptance", nil) }, ""},
		{"binding", func(name string) string { return vpcOwnerConfig(name) + securityGroupConfig(name+"-sg", false) },
			func(name string) string { return vpcBindingConfig(name, name+"-sg", true) }, ""},
		{"takeover-shrink", func(name string) string { return claimClusterConfig("test", name, "acceptance", 3, token) },
			func(name string) string { return claimClusterConfig("test", name, "acceptance", 1, token) }, clusterType + ".test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-silent-" + tc.name
			c := newCLIRun(t)
			s := newSignIn(t, c)
			c.destroyOnCleanup()
			if tc.before != nil {
				c.write(tc.before(name))
				c.must("apply", "-auto-approve")
			}
			if tc.forget != "" {
				c.must("state", "rm", tc.forget)
			}
			c.write(tc.after(name))
			saved := filepath.Join(c.dir, "saved.tfplan")
			c.must("plan", "-out="+saved)
			s.silent.Store(lostRequests)
			c.must("apply", saved)
			if left := s.silent.Load(); left != 0 {
				t.Errorf("the apply left %d token requests to lose", left)
			}
			c.must("plan", "-detailed-exitcode")
		})
	}
}

// An apply plans the create of a replacement again. By then the old object can be
// gone or deposed, so a sign-in that is silent just then must not stop it.
func TestAccSilentSignIn_ApplyFinishesACheckedReplacement(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	for _, tc := range []struct {
		name        string
		createFirst bool
		tainted     bool
		lost        int32
	}{
		{"delete-first", false, false, lostRequests - 2}, // The delete doesn't start a second round.
		{"create-first", true, false, lostRequests},
		{"tainted", true, true, lostRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config := func(id string) string {
				return fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  allow_replace = true\n%s\n  lifecycle {\n    create_before_destroy = %t\n  }\n}\n",
					networkType, id, generatedNetworkFabric, tc.createFirst)
			}
			name, address := "acc-silent-swap-"+tc.name, networkType+".test"
			c := newCLIRun(t)
			s := newSignIn(t, c)
			c.destroyOnCleanup()
			c.write(config(name))
			c.must("apply", "-auto-approve")
			uid := c.heldUID(address)
			if tc.tainted {
				c.must("taint", address)
			}
			c.write(config(name + "-b"))
			saved := filepath.Join(c.dir, "saved.tfplan")
			c.must("plan", "-out="+saved)
			s.silent.Store(tc.lost)
			c.must("apply", saved)
			if now := c.heldUID(address); now == "" || now == uid {
				t.Errorf("state holds network %q, want a new one", now)
			}
			if rows := c.rowsAt(address); len(rows) != 1 {
				t.Errorf("state has %d objects at %s, want 1", len(rows), address)
			}
			c.must("plan", "-detailed-exitcode")
		})
	}
}

// Each provider block signs in on its own, and one that can't doesn't take the
// checks from the other.
func TestAccSilentSignIn_OnlyTheSilentAliasIsUnchecked(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	c := newCLIRun(t)
	answers := c.endpoint()
	s := newSignIn(t, c)
	c.write(fmt.Sprintf("provider %q {}\nprovider %q {\n  alias = \"answers\"\n  endpoint = %q\n}\n", "k0rdent", "k0rdent", answers) +
		silentSignInConfig("acc-silent-alias", true) +
		strings.NewReplacer("acc-silent-alias", "acc-silent-alias-two", `"test"`, `"two"`, `"other"`, `"another"`, "{\n  id", "{\n  provider = k0rdent.answers\n  id").
			Replace(silentSignInConfig("acc-silent-alias", true)))
	s.refuses.Store(true)
	out := c.must("plan", "-no-color")
	s.refuses.Store(false)
	mustSay(t, "the plan", out, uncheckedPlan, "4 to add")
	if strings.Contains(out, ".two,") || strings.Contains(out, ".another,") {
		t.Errorf("the plan warns about an object of the other provider block:\n%s", out)
	}
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
}

// Subscriptions planned side by side share one request for the list, and every
// one of them has to be named when that got no answer.
func TestAccSilentSignIn_EveryUncheckedObjectIsNamed(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	const name = "acc-silent-each"
	c := newCLIRun(t)
	s := newSignIn(t, c)
	want := map[string]bool{clusterType + ".test": true}
	config := silentSignInConfig(name, true)
	for i := range 3 {
		hook := fmt.Sprintf("hook%d", i)
		config += strings.Replace(webhookConfigFixedSecret(webhookURL(name+hook), nil, name), `"test" {`, fmt.Sprintf("%q {", hook), 1)
		want[webhookType+"."+hook] = true
	}
	c.write(config)
	c.destroyOnCleanup()
	s.silent.Store(1 << 20)
	out := c.must("plan", "-json")
	s.silent.Store(0)
	for line := range strings.Lines(out) {
		var said struct {
			Diagnostic struct{ Summary, Address string }
		}
		if err := json.Unmarshal([]byte(line), &said); err == nil && said.Diagnostic.Summary == uncheckedPlan {
			delete(want, said.Diagnostic.Address)
		}
	}
	if len(want) != 0 {
		t.Errorf("no warning for %v:\n%s", want, out)
	}
	c.must("apply", "-auto-approve")
	if out := c.must("plan", "-detailed-exitcode"); strings.Contains(out, uncheckedPlan) {
		t.Errorf("the plan after the outage:\n%s", out)
	}
}
