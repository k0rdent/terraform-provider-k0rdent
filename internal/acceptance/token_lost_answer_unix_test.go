//go:build unix

package acceptance

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// lostWrite makes a run's token write end without a usable answer.
type lostWrite struct {
	status int  // What the provider gets, or 0 for a dropped connection.
	landed bool // The platform takes the write all the same.
	blind  bool // Every read of the cluster after the write is refused.
}

func (l lostWrite) String() string {
	answer := "dropped"
	if l.status != 0 {
		answer = fmt.Sprint(l.status)
	}
	return fmt.Sprintf("%s/landed=%t", answer, l.landed)
}

// lostWrites is every answer that leaves open whether the write landed.
func lostWrites() []lostWrite {
	var all []lostWrite
	for _, status := range []int{0, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		all = append(all, lostWrite{status: status}, lostWrite{status: status, landed: true})
	}
	return all
}

// answerWith answers for the platform. A status of 0 drops the connection.
func answerWith(t *testing.T, w http.ResponseWriter, status int) {
	if status == 0 {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(`{"error":{"code":1,"reason":"TEST","message":"answered by the test"}}`)); err != nil {
		t.Error(err)
	}
}

// losesTokenWrite is a cluster with the earlier token whose apply of the later
// one failed, because the write's answer was lost.
func losesTokenWrite(t *testing.T, name string, lost lostWrite) *cliRun {
	t.Helper()
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	var armed, wrote atomic.Bool
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if !armed.Load() || req.URL.Path != path {
			return false
		}
		if req.Method == http.MethodGet {
			if !lost.blind || !wrote.Load() {
				return false
			}
			answerWith(t, w, http.StatusForbidden)
			return true
		}
		wrote.Store(true)
		if lost.landed {
			setToken(t, path, laterToken)
		}
		answerWith(t, w, lost.status)
		return true
	})
	c.write(retagged(earlierToken).config(name))
	c.must("apply", "-auto-approve")
	c.write(retagged(laterToken).config(name))
	armed.Store(true)
	c.step("the write whose answer is lost", 1, "write the cluster's create token", "apply", "-auto-approve")
	armed.Store(false)
	if !wrote.Load() {
		t.Fatal("the token write was never sent")
	}
	requireToken(t, name, map[bool]string{true: laterToken, false: earlierToken}[lost.landed])
	return c
}

func setToken(t *testing.T, path, token string) {
	t.Helper()
	tags := fakeTags(t, path)
	tags[createTokenKey] = token
	mustSend(t, http.MethodPatch, path, string(mustJSON(t, map[string]any{"tags": tags})))
}

// importedElsewhere is another deployment that imported the cluster and set a
// token of its own.
func importedElsewhere(t *testing.T, name, token string) *cliRun {
	t.Helper()
	b := newCLIRun(t)
	b.write(strings.Replace(retagged(token).config(name), name+"-sg", name+"-other-sg", 1))
	b.must("import", clusterType+".test", name)
	b.must("apply", "-auto-approve")
	requireToken(t, name, token)
	return b
}

// dashed makes an ID of a test's parts, short enough for the platform.
func dashed(parts ...string) string {
	return strings.NewReplacer(" -refresh=false", "-nr", " ", "-", "/", "-", "=", "-", ",", "").Replace(strings.Join(parts, "-"))
}

// madeElsewhere is another deployment that made a cluster of its own under the
// name, after the first one was deleted.
func madeElsewhere(t *testing.T, name, token string) *cliRun {
	t.Helper()
	path := clusterAPIPath(name)
	uid := fakeUID(t, path)
	mustSend(t, http.MethodDelete, path, "")
	awaitFakeGone(t, path)
	b := newCLIRun(t)
	b.write(strings.Replace(retagged(token).config(name), name+"-sg", name+"-other-sg", 1))
	b.must("apply", "-auto-approve")
	requireToken(t, name, token)
	if fakeUID(t, path) == uid {
		t.Fatal("the other deployment's cluster has the first one's uid")
	}
	return b
}

// anothers covers the two ways another deployment can acquire a cluster with
// A's name.
var anothers = []string{"imported", "made again"}

// actsBesideAnother runs the command in then with A's state after another
// deployment sets a token. The UID determines whether A's row identifies the
// cluster.
func actsBesideAnother(t *testing.T, a *cliRun, name, token, others, then, how string) {
	t.Helper()
	if token == others {
		t.Fatalf("both deployments configure %q", token)
	}
	if how == "made again" {
		leavesTheirCluster(t, a, madeElsewhere(t, name, others), name, token, then)
		return
	}
	actsOnItsOwn(t, a, importedElsewhere(t, name, others), name, token, then)
}

// actsOnItsOwn tests deployment A after B imports and tags A's cluster. Apply
// writes only A's name and token. Destroy deletes the cluster.
func actsOnItsOwn(t *testing.T, a, b *cliRun, name, token, then string) {
	t.Helper()
	path := clusterAPIPath(name)
	s := retagged(token)
	uid, tags := fakeUID(t, path), fakeTags(t, path)
	if args := strings.Fields(then); args[0] == "destroy" {
		a.write(s.config(name))
		a.deletesOnce(path, args[1:]...)
	} else {
		s.display = "renamed"
		a.write(s.config(name))
		writes := clusterWrites(t, path, 2) // The name, and the token after it.
		a.step("apply to the row's cluster", 0, tokenRewritten, append(args, "-auto-approve")...)
		writes(then)
		tags[createTokenKey] = token
		row := decodeFakeRow(t, path)
		if row["state"] != "active" || row["displayName"] != "renamed" || fakeUID(t, path) != uid || !maps.Equal(fakeTags(t, path), tags) {
			t.Errorf("the cluster reads %v named %v with %v, want %v", row["state"], row["displayName"], fakeTags(t, path), tags)
		}
		a.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
		a.deletesOnce(path)
	}
	b.must("destroy", "-auto-approve")
}

// leavesTheirCluster tests deployment A after another cluster takes the
// original name. Its token differs from A's configured token even if A tried it
// earlier. Apply fails and destroy removes only the row.
func leavesTheirCluster(t *testing.T, a, b *cliRun, name, token, then string) {
	t.Helper()
	path := clusterAPIPath(name)
	s := retagged(token)
	want, says := 0, ""
	switch then {
	case "apply":
		s.display, want, says = "renamed", 1, setBackToken
	case "destroy -refresh=false":
		says = "sent nothing to it"
	}
	a.write(s.config(name))
	a.leaves(path, want, says, append(strings.Fields(then), "-auto-approve")...)
	a.leaves(path, 0, "", "destroy", "-auto-approve")
	requireNoManagedState(t, a)
	b.step("the other deployment's plan", 0, "No changes", "plan", "-detailed-exitcode")
	b.must("destroy", "-auto-approve")
}

// TestAccCreateToken_LostAnswerIsNoProof loses the response to A's token write.
// Before A reads again, another deployment sets the attempted token if the
// write failed or the previous token if it succeeded. The attempted token can't
// authorize A to manage a cluster with a different UID.
func TestAccCreateToken_LostAnswerIsNoProof(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	for _, lost := range lostWrites() {
		for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
			for _, how := range anothers {
				t.Run(lost.String()+"/"+then+"/"+how, func(t *testing.T) {
					t.Parallel()
					name := dashed("lost", lost.String(), then, how)
					a := losesTokenWrite(t, name, lost)
					holds, others := earlierToken, laterToken
					if lost.landed {
						holds, others = laterToken, earlierToken
					}
					actsBesideAnother(t, a, name, holds, others, then, how)
				})
			}
		}
	}
}

// TestAccCreateToken_LostAnswerRecovers checks that the same configuration
// recovers the cluster after each simulated lost response. Destroy can also run
// without a preceding apply.
func TestAccCreateToken_LostAnswerRecovers(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	for _, lost := range lostWrites() {
		for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
			t.Run(lost.String()+"/"+then, func(t *testing.T) {
				t.Parallel()
				name := dashed("own", lost.String(), then)
				path := clusterAPIPath(name)
				c := losesTokenWrite(t, name, lost)
				uid := fakeUID(t, path)
				c.step(then, 0, "", append(strings.Fields(then), "-auto-approve")...)
				if then == "apply" {
					c.finishes(name, uid)
					return
				}
				awaitFakeGone(t, path)
			})
		}
	}
}

// TestAccCreateToken_RefusedWriteIsNoProof simulates another deployment setting
// A's rejected token before A reads the cluster. A must still verify the UID in
// its row before treating the cluster as its own.
func TestAccCreateToken_RefusedWriteIsNoProof(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	refused := lostWrite{status: http.StatusForbidden, landed: true}
	for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
		for _, how := range anothers {
			t.Run(then+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("refused-same", then, how)
				a := losesTokenWrite(t, name, refused)
				actsBesideAnother(t, a, name, earlierToken, laterToken, then, how)
			})
		}
	}
}

// keepsTriedToken prepares legacy private data containing digests of observed
// tokens and the digest of a token the provider tried to write but never
// confirmed.
func keepsTriedToken(t *testing.T, name string) *cliRun {
	t.Helper()
	address := clusterType + ".test"
	c := newCLIRun(t)
	c.write(retagged(earlierToken).config(name))
	c.must("apply", "-auto-approve")
	digest := func(token string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(token))) }
	if got := rowTokenDigest(t, c, address); got != digest(earlierToken) {
		t.Fatalf("the row holds digest %q, not the one of the earlier token", got)
	}
	private := c.privateState(address)
	private["next_token_digest"] = mustJSON(t, digest(laterToken))
	private["ownership_digests"] = mustJSON(t, map[string]string{"token": digest(laterToken), "receipt": digest("a receipt")})
	editStateInstance(t, c, address, func(instance map[string]json.RawMessage) {
		instance["private"] = mustJSON(t, base64.StdEncoding.EncodeToString(mustJSON(t, private)))
	})
	return c
}

// TestAccCreateToken_LeftoverPendingDigestIsIgnored checks that a legacy digest
// for an unconfirmed token can't authorize a different cluster or mask a token
// change on the original cluster.
func TestAccCreateToken_LeftoverPendingDigestIsIgnored(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state")
	for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
		for _, how := range anothers {
			t.Run(then+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("leftover-pending", then, how)
				actsBesideAnother(t, keepsTriedToken(t, name), name, earlierToken, laterToken, then, how)
			})
		}
	}
	t.Run("the tried token configured", func(t *testing.T) {
		t.Parallel()
		const name = "leftover-pending-own"
		path := clusterAPIPath(name)
		c := keepsTriedToken(t, name)
		uid := fakeUID(t, path)
		c.write(retagged(laterToken).config(name))
		writes := clusterWrites(t, path, 1)
		c.step("write the token", 0, tokenRewritten, "apply", "-auto-approve", "-refresh=false")
		writes("the apply")
		c.finishes(name, uid)
	})
}

// TestAccCreateToken_LostAnswerAndLostRead loses both the write response and
// the subsequent read. State retains the previous token, but the UID still
// identifies the original cluster even if the write succeeded. The provider
// must leave another deployment's cluster untouched.
func TestAccCreateToken_LostAnswerAndLostRead(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	lost := lostWrite{status: http.StatusBadGateway, blind: true}
	for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
		for _, how := range anothers {
			t.Run("another's/"+then+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := dashed("blind-other", then, how)
				a := losesTokenWrite(t, name, lost)
				actsBesideAnother(t, a, name, earlierToken, laterToken, then, how)
			})
		}
	}
	landed := lost
	landed.landed = true
	for _, how := range []string{"apply", "destroy", "destroy -refresh=false", "adopt"} {
		t.Run("landed/"+how, func(t *testing.T) {
			t.Parallel()
			name := dashed("blind-own", how)
			c := losesTokenWrite(t, name, landed)
			uid := fakeUID(t, clusterAPIPath(name))
			switch how {
			case "destroy", "destroy -refresh=false":
				c.deletesOnce(clusterAPIPath(name), strings.Fields(how)[1:]...)
				return
			case "adopt":
				c.write(formatted(strings.Replace(retagged(laterToken).config(name), "  node_pool", "  adopt_only = true\n  on_create_timeout = \"keep\"\n  node_pool", 1)))
				c.step("adopt without a refresh", 0, "", "apply", "-auto-approve", "-refresh=false")
				c.finishes(name, uid)
				return
			}
			c.step("apply the same configuration", 0, "", "apply", "-auto-approve")
			c.finishes(name, uid)
		})
	}
}

// TestAccCreateToken_CancelledTokenWrite cancels a stalled token write. Even if
// the follow-up read stalls, the run must stop in time to save state. The test
// checks recovery with the same configuration and immediate destroy.
func TestAccCreateToken_CancelledTokenWrite(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the answer to the token write")
	for _, then := range []string{"", "apply", "destroy"} {
		blind := then != ""
		t.Run(fmt.Sprintf("blind=%t/%s", blind, cmp.Or(then, "plan")), func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("cancelled-token-%t%s", blind, then)
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			var armed, wrote atomic.Bool
			sent, release := make(chan struct{}, 1), make(chan struct{})
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				if !armed.Load() || resp.Request.URL.Path != path {
					return nil
				}
				if resp.Request.Method == http.MethodPatch {
					wrote.Store(true)
					sent <- struct{}{}
					<-release
				} else if blind && wrote.Load() {
					<-release
				}
				return nil
			}, nil)
			c.write(retagged(earlierToken).config(name))
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, path)
			c.write(retagged(laterToken).config(name))
			armed.Store(true)
			p := interruptedPost{c: c}
			p.start(t)
			select {
			case <-sent:
			case out := <-p.done:
				t.Fatalf("the apply ended before the token write:\n%s", out)
			}
			p.signal(syscall.SIGINT)
			if !p.stopsWithin(8 * time.Second) {
				t.Error("the cancelled run took longer than a pipeline gives it")
			}
			armed.Store(false)
			close(release)
			requireToken(t, name, laterToken)
			switch then {
			case "destroy":
				c.deletesOnce(path)
				return
			case "apply":
				c.step("apply again", 0, "", "apply", "-auto-approve")
			}
			c.finishes(name, uid)
		})
	}
}

// TestAccCreateToken_GivenUpTokenLandsLate simulates a token write that
// succeeds after the response is lost and the configuration reverts. The next
// apply restores the configured token, leaving an empty plan. Destroy can also
// run immediately.
func TestAccCreateToken_GivenUpTokenLandsLate(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	for back, token := range map[string]string{"earlier": earlierToken, "third": "a-third-token", "none": ""} {
		for _, then := range []string{"apply", "destroy", "destroy -refresh=false"} {
			t.Run(back+"/"+then, func(t *testing.T) {
				t.Parallel()
				name := dashed("late-given-up", back, then)
				path := clusterAPIPath(name)
				c := losesTokenWrite(t, name, lostWrite{status: http.StatusBadGateway})
				uid := fakeUID(t, path)
				wanted := retagged(token)
				c.write(wanted.config(name))
				c.must("apply", "-refresh-only", "-auto-approve")
				setToken(t, path, laterToken)
				if then != "apply" {
					c.deletesOnce(path, strings.Fields(then)[1:]...)
					return
				}

				// Without a configured token the one on the cluster stays.
				says, patches, held := tokenRewritten, 2, token
				if token == "" {
					says, patches, held = "", 1, laterToken
				}
				wanted.display = "renamed"
				c.write(wanted.config(name))
				writes := clusterWrites(t, path, patches)
				c.step("apply the configured token", 0, says, "apply", "-auto-approve")
				writes("the apply")
				requireToken(t, name, held)
				if got := decodeFakeRow(t, path)["displayName"]; got != "renamed" {
					t.Errorf("the cluster is named %v", got)
				}
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")

				c.write(retagged(laterToken).config(name))
				c.step("set the given up token again", 0, "", "apply", "-auto-approve")
				c.finishes(name, uid)
			})
		}
	}
}

// TestAccCreateToken_UnwrittenTokenIsNamedWhenTrue checks the error when an
// update fails before the token write. The error should promise a retry only if
// the same cluster still lacks the configured token, even when another
// deployment set the current token.
func TestAccCreateToken_UnwrittenTokenIsNamedWhenTrue(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const says = "create token wasn't changed yet"
	for _, tc := range []struct {
		name string
		meet func(t *testing.T, path string) // What happens to the cluster during the apply.
		said bool
	}{
		{"nothing else", func(*testing.T, string) {}, true},
		{"another deployment's token", func(t *testing.T, path string) { setToken(t, path, "somebody-elses") }, true},
		{"the same token", func(t *testing.T, path string) { setToken(t, path, laterToken) }, false},
		{"deleting", func(t *testing.T, path string) { mustSend(t, http.MethodDelete, path, "") }, false},
		{"gone", func(t *testing.T, path string) { mustSend(t, http.MethodDelete, path, ""); awaitFakeGone(t, path) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := dashed("unwritten", strings.ReplaceAll(tc.name, "'", ""))
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			var armed atomic.Bool
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodPatch || req.URL.Path != path || !armed.Swap(false) {
					return false
				}
				tc.meet(t, path)
				answerWith(t, w, http.StatusBadRequest)
				return true
			})
			c.write(retagged(earlierToken).config(name))
			c.must("apply", "-auto-approve")
			after := retagged(laterToken)
			after.display = "after"
			c.write(after.config(name))
			armed.Store(true)
			out, code := c.runCode("apply", "-auto-approve")
			said := strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", "")), " "), says)
			if code != 1 || said != tc.said {
				t.Errorf("the apply exited %d and named the token %t, want 1 and %t:\n%s", code, said, tc.said, out)
			}
			switch tc.name {
			case "deleting":
				awaitFakeGone(t, path)
			case "nothing else", "the same token", "another deployment's token":
				c.step("the next apply", 0, "", "apply", "-auto-approve")
				requireToken(t, name, laterToken)
			}
			c.must("apply", "-refresh-only", "-auto-approve")
			c.must("destroy", "-auto-approve")
		})
	}
}

// TestAccCreateToken_CancelledBeforeTheTokenWrite checks that cancellation
// before the token write skips the diagnostic read to leave time for saving
// state.
func TestAccCreateToken_CancelledBeforeTheTokenWrite(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the answer to the change before the token write")
	const name = "cancelled-unwritten"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	var armed, cancelled atomic.Bool
	var reads atomic.Int32
	sent, release := make(chan struct{}, 1), make(chan struct{})
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if !armed.Load() || req.URL.Path != path {
			return false
		}
		if req.Method == http.MethodPatch {
			sent <- struct{}{}
			<-release
			answerWith(t, w, http.StatusBadGateway)
			return true
		}
		if cancelled.Load() {
			reads.Add(1)
		}
		return false
	})
	c.write(retagged(earlierToken).config(name))
	c.must("apply", "-auto-approve")
	after := retagged(laterToken)
	after.display = "after"
	c.write(after.config(name))
	armed.Store(true)
	p := interruptedPost{c: c}
	p.start(t)
	select {
	case <-sent:
	case out := <-p.done:
		t.Fatalf("the apply ended before its first write:\n%s", out)
	}
	cancelled.Store(true)
	p.signal(syscall.SIGINT)
	out := <-p.done
	armed.Store(false)
	close(release)
	if n := reads.Load(); n != 0 || strings.Contains(out, "token wasn't changed") {
		t.Errorf("the cancelled run read the cluster %d times:\n%s", n, out)
	}
	c.step("apply again", 0, "", "apply", "-auto-approve")
	requireToken(t, name, laterToken)
	c.destroysCleanly(name)
}

// A token write answered with 202 needs a read to prove it. A run cancelled
// during that read still gets its answer and records the token.
func TestAccCreateToken_CancelledWhileConfirming(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds the read after the token write")
	const name = "cancelled-confirm"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	var armed, wrote atomic.Bool
	reading := make(chan struct{}, 1)
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if !armed.Load() || resp.Request.Method != http.MethodPatch || resp.Request.URL.Path != path {
			return nil
		}
		wrote.Store(true)
		return rewriteResponse(resp, http.StatusAccepted, decodeFakeRow(t, path))
	}, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet || req.URL.Path != path || !wrote.Swap(false) {
			return false
		}
		reading <- struct{}{}
		// The cancel either ends this read or leaves it time to be answered.
		select {
		case <-req.Context().Done():
		case <-time.After(time.Second):
		}
		return false
	})
	c.write(retagged(earlierToken).config(name))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, path)
	c.write(retagged(laterToken).config(name))
	armed.Store(true)
	p := interruptedPost{c: c}
	p.start(t)
	select {
	case <-reading:
	case out := <-p.done:
		t.Fatalf("the apply ended before the read:\n%s", out)
	}
	p.signal(syscall.SIGINT)
	<-p.done
	armed.Store(false)
	c.finishes(name, uid)
}
