package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func submissionAnswer(status int, body string) createAnswer {
	return createAnswer{
		resp: &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)),
		},
		body: []byte(body),
	}
}

// submissionCreate is a cluster create with a token whose sends all
// get answer and whose reads all get lookup. It counts both.
func submissionCreate(answer createAnswer, lookup createLookup) (*convergingCreate, *int, *int) {
	sends, reads := 0, 0
	c := &convergingCreate{
		key:  createKey{id: "tf-0123456789abcdef", token: "t"},
		kind: "cluster", what: "create the cluster", resourceName: "k0rdent_kubernetes_cluster",
		importID: func(id string) string { return id },
		send:     func(context.Context) createAnswer { sends++; return answer },
		lookup:   func(context.Context, string) createLookup { reads++; return lookup },
	}
	return c, &sends, &reads
}

func TestExplicitIDsUseARandomTokenPerCreate(t *testing.T) {
	first, second := explicitIDCreateKeys(t)
	t.Run("independent empty states get different tokens", func(t *testing.T) {
		if first.token == second.token {
			t.Errorf("two independent creates share token %q", first.token)
		}
	})
	t.Run("a conflict cannot adopt another create's object", func(t *testing.T) {
		checkExplicitIDConflictRefusal(t, first, second)
	})
	t.Run("retries keep their own token", func(t *testing.T) {
		checkExplicitIDRetryToken(t, first)
	})
}

func explicitIDCreateKeys(t *testing.T) (createKey, createKey) {
	t.Helper()
	configured := types.StringValue("cluster-from-config")
	first, err := newCreateKey(configured, true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newCreateKey(configured, true)
	if err != nil {
		t.Fatal(err)
	}
	return first, second
}

func checkExplicitIDConflictRefusal(t *testing.T, first, second createKey) {
	t.Helper()
	sends := 0
	c := convergingCreate{
		key: second, kind: "cluster", what: "create the cluster", resourceName: "k0rdent_kubernetes_cluster",
		importID: func(id string) string { return id },
		send: func(context.Context) createAnswer {
			sends++
			return submissionAnswer(http.StatusConflict, idTaken)
		},
		lookup: func(context.Context, string) createLookup {
			return createLookup{found: true, token: first.token, uid: "first-create-uid"}
		},
	}
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made.id != "" || made.uid != "" || sends != 1 {
		t.Errorf("outcome %v, made %+v, sends %d, want one refused send and empty state", outcome, made, sends)
	}
	if !diags.HasError() {
		t.Error("adopting another create's object reported no error")
	}
}

func checkExplicitIDRetryToken(t *testing.T, key createKey) {
	t.Helper()
	api := newClusterAPI(t)
	api.answer = func(n int, id string, w http.ResponseWriter) bool {
		if n != 1 {
			return false
		}
		api.hidden[id] = true
		return loseAnswer(t, w)
	}
	resp := createCluster(t, api.serve(), key.id, key.token)
	if resp.Diagnostics.HasError() {
		t.Errorf("the retry was not recorded: %v", summaries(resp.Diagnostics))
	}
	if len(api.sent) != 2 || stateID(t, resp.State) != key.id {
		t.Errorf("sends %d, recorded id %q, want two sends under %q", len(api.sent), stateID(t, resp.State), key.id)
	}
	if len(api.sentTokens) != 2 || api.sentTokens[0] == "" || api.sentTokens[0] != api.sentTokens[1] || api.sentTokens[0] != key.token {
		t.Errorf("production create bodies did not carry the same create token on both requests")
	}
}

func summaries(diags diag.Diagnostics) []string {
	var out []string
	for _, d := range diags {
		out = append(out, d.Summary())
	}
	return out
}

// errNoConnection is a create that never reached the platform.
var errNoConnection = &url.Error{Op: "Post", URL: "https://k0rdent.test", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}

// A create that can't reach the platform is sent createAttempts times in all,
// then reported, with nothing to record.
func TestAnUnsentCreateIsSentAtMostCreateAttemptsTimes(t *testing.T) {
	c, sends, reads := submissionCreate(createAnswer{err: errNoConnection}, createLookup{})
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made.id != "" || !diags.HasError() {
		t.Errorf("outcome %v, made %+v, diags %v, want a failure with nothing made", outcome, made, summaries(diags))
	}
	if *sends != createAttempts {
		t.Errorf("creates sent = %d, want %d", *sends, createAttempts)
	}
	if *reads != createAttempts {
		t.Errorf("readbacks = %d, want one after each of %d failed sends", *reads, createAttempts)
	}
}

// A create that may have reached the platform is looked for until the window
// ends. If nothing shows up it's sent once more, under the ID that the platform
// takes only once. After a 201 it isn't, since the object was made.
func TestACreateThatMayHaveLandedIsSentOnceMore(t *testing.T) {
	for name, tc := range map[string]struct {
		answer createAnswer
		sends  int
	}{
		"no answer":          {createAnswer{err: errors.New("connection reset")}, 2},
		"reset while read":   {createAnswer{err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}, 2},
		"no token":           {createAnswer{err: errors.Join(k0rdent.ErrTokenMint, errNoConnection)}, 2},
		"200 without ID":     {createAnswer{resp: &http.Response{StatusCode: http.StatusOK, Status: "200 OK"}}, 2},
		"201 without ID":     {createAnswer{resp: &http.Response{StatusCode: http.StatusCreated, Status: "201 Created"}}, 1},
		"201 that broke off": {createAnswer{err: &k0rdent.APIError{StatusCode: http.StatusCreated}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c, sends, reads := submissionCreate(tc.answer, createLookup{})
			var waited time.Duration
			c.sleep = func(_ context.Context, d time.Duration) error { waited += d; return nil }
			outcome, made, diags := c.run(t.Context())
			if outcome != createFailed || made != (createdAs{}) || !diags.HasError() {
				t.Errorf("outcome %v, made %+v, diags %v, want an error and nothing recorded", outcome, made, summaries(diags))
			}
			if *sends != tc.sends || *reads < 2*tc.sends || waited < time.Duration(tc.sends)*createVisibilityWindow {
				t.Errorf("%d sends, %d reads over %s, want %d sends and a full window of reads after each", *sends, *reads, waited, tc.sends)
			}
		})
	}
}

// The first create can land after the last read that looked for it. The second
// is then refused, and the object the first one made is recovered by its token.
func TestARefusedSecondSendFindsTheFirstOne(t *testing.T) {
	refusals := map[string]createAnswer{
		"409":           {resp: &http.Response{StatusCode: http.StatusConflict, Status: "409 Conflict"}, body: []byte(`{"error":{"code":409,"message":"already exists"}}`)},
		"quota taken":   {resp: &http.Response{StatusCode: http.StatusConflict, Status: "409 Conflict"}, body: []byte(`{"error":{"code":409,"message":"quota","reason":"QUOTA_EXCEEDED"}}`)},
		"no servers":    {resp: &http.Response{StatusCode: http.StatusUnprocessableEntity, Status: "422"}, body: []byte(`{"error":{"code":422,"message":"no servers"}}`)},
		"lost again":    {err: errors.New("connection reset")},
		"seen at check": {rejected: errors.New("cannot resend create without confirming absence")},
	}
	for name, second := range refusals {
		for owner, token := range map[string]string{"ours": "t", "another's": "other", "unseen": ""} {
			t.Run(name+"/"+owner, func(t *testing.T) {
				c, sends, _ := submissionCreate(createAnswer{}, createLookup{})
				late := 3
				c.sleep = func(context.Context, time.Duration) error { return nil }
				c.send = func(context.Context) createAnswer {
					*sends++
					if *sends == 1 {
						return createAnswer{err: errors.New("connection reset")}
					}
					return second
				}
				c.lookup = func(context.Context, string) createLookup {
					if *sends == 2 && token != "" {
						late--
					}
					return createLookup{found: late < 0, token: token, uid: "first-create"}
				}
				if token == "" {
					c.lookup = func(context.Context, string) createLookup { return createLookup{} }
				}
				createVisibilityReads(c)
				outcome, made, diags := c.run(t.Context())
				if *sends != 2 {
					t.Errorf("%d sends, want 2", *sends)
				}
				if owner == "ours" {
					if outcome != createDone || made.uid != "first-create" || diags.HasError() {
						t.Errorf("outcome %v, made %+v, %s", outcome, made, diagText(diags))
					}
					return
				}
				want := "Could not confirm the cluster was created"
				if owner != "unseen" {
					want = "already exists"
				}
				if errs := diags.Errors(); outcome != createFailed || made != (createdAs{}) || len(errs) != 1 || !strings.Contains(errs[0].Summary(), want) {
					t.Errorf("outcome %v, made %+v, %s, want one error with %q and nothing recorded", outcome, made, diagText(diags), want)
				}
			})
		}
	}
}

// createVisibilityReads makes the window hold several reads.
func createVisibilityReads(c *convergingCreate) {
	c.retryWait.Interval = createVisibilityWindow / 20
}

func TestALostAnswerIsReadUntilTheObjectShows(t *testing.T) {
	c, sends, reads := submissionCreate(createAnswer{err: errors.New("connection reset")}, createLookup{})
	c.sleep = func(context.Context, time.Duration) error { return nil }
	createVisibilityReads(c)
	c.lookup = func(context.Context, string) createLookup {
		*reads++
		if *reads == 2 {
			return createLookup{found: true, token: "t", uid: "seen-late"}
		}
		return createLookup{}
	}
	outcome, made, diags := c.run(context.Background())
	if outcome != createDone || made.uid != "seen-late" || diags.HasError() {
		t.Errorf("outcome %v, made %+v, diags %v, want the create recovered", outcome, made, summaries(diags))
	}
	if *sends != 1 || *reads != 2 {
		t.Errorf("sends %d, readbacks %d, want one send and two reads", *sends, *reads)
	}
}

// A send cut short by the run's own interrupt is read back once, with a time
// limit of its own. An object it finds is recorded only if it's the create's
// own, and nothing is sent again.
func TestAnInterruptedCreateIsReadBackOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		seen createLookup
		want createOutcome
		uid  string
	}{
		"its own":      {seen: createLookup{found: true, token: "t", uid: "made"}, want: createDone, uid: "made"},
		"another one":  {seen: createLookup{found: true, token: "other", uid: "theirs"}, want: createFailed},
		"nothing":      {want: createFailed},
		"a failed one": {seen: createLookup{err: context.DeadlineExceeded}, want: createFailed},
	} {
		c, sends, reads := submissionCreate(createAnswer{err: context.Canceled}, tc.seen)
		read := c.lookup
		c.lookup = func(ctx context.Context, id string) createLookup {
			if ctx.Err() != nil {
				t.Errorf("%s: the read runs on the cancelled context", name)
			}
			return read(ctx, id)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		outcome, made, diags := c.run(ctx)
		if outcome != tc.want || made.uid != tc.uid || diags.HasError() != (tc.want == createFailed) {
			t.Errorf("%s: outcome %v, made %+v, diags %v", name, outcome, made, summaries(diags))
		}
		if *sends != 1 || *reads != 1 {
			t.Errorf("%s: sends %d, reads %d, want one of each", name, *sends, *reads)
		}
	}
}

// A 409 whose read back fails is reported with both: the platform's answer
// and the failed read. Nothing is recorded, since the 409 says the id is
// taken and nothing shows this call took it.
func TestA409WhoseReadBackFailsReportsBoth(t *testing.T) {
	c, sends, _ := submissionCreate(
		submissionAnswer(http.StatusConflict, `{"error":{"code":409,"message":"cluster already exists in project"}}`),
		createLookup{err: errors.New("read timed out")})
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made.id != "" || *sends != 1 {
		t.Errorf("outcome %v, made %+v, sends %d, want one failed send", outcome, made, *sends)
	}
	got := strings.Join(summaries(diags.Errors()), " | ")
	if len(diags.Errors()) != 2 || !strings.Contains(got, "Could not read the cluster back after its create") {
		t.Errorf("errors = %s, want the 409 and the failed read", got)
	}
}

// TestAGatewayErrorWhoseReadBackFailsRecordsNothing checks that a failed read
// after a gateway error leaves no row. The next run looks up the same ID
// before attempting another create.
func TestAGatewayErrorWhoseReadBackFailsRecordsNothing(t *testing.T) {
	c, sends, _ := submissionCreate(
		submissionAnswer(http.StatusBadGateway, `{"error":{"code":502,"message":"bad gateway"}}`),
		createLookup{err: errors.New("read timed out")})
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made != (createdAs{}) || *sends != 1 {
		t.Errorf("outcome %v, made %+v, sends %d, want one send and nothing recorded", outcome, made, *sends)
	}
	if !diags.HasError() {
		t.Error("an unconfirmed create reported no error")
	}
}

// A kind that says more about a refusal than the platform's answer reports it
// once, in its own words.
func TestARefusalTheKindExplainsIsReportedOnce(t *testing.T) {
	c, _, _ := submissionCreate(
		submissionAnswer(http.StatusBadRequest, `{"error":{"code":400,"message":"vpc not found"}}`),
		createLookup{})
	c.refused = func(diags *diag.Diagnostics, _ *http.Response, _ []byte) bool {
		diags.AddError("The kind's own refusal", "detail")
		return true
	}
	outcome, _, diags := c.run(context.Background())
	if outcome != createFailed {
		t.Errorf("outcome %v, want createFailed", outcome)
	}
	if got := summaries(diags.Errors()); len(got) != 1 || got[0] != "The kind's own refusal" {
		t.Errorf("errors = %v, want only the kind's own refusal", got)
	}
}

const idTaken = `{"error":{"code":409,"message":"cluster already exists in project"}}`

func TestAnSDKCreateConflictWithAnAbsentIDReadsItOnce(t *testing.T) {
	c, sends, reads := submissionCreate(submissionAnswer(http.StatusConflict, idTaken), createLookup{})
	c.useSDK = true
	c.key.durableToken = true
	outcome, _, ds := c.run(t.Context())
	if outcome != createFailed || !ds.HasError() || *sends != 1 || *reads != 1 {
		t.Errorf("conflict gave outcome %v, diagnostics %v, %d sends and %d reads; want one send, one lookup and a refusal",
			outcome, ds, *sends, *reads)
	}
}

// A durable token proves which apply made an object, but only its UID binds
// that proof to one object. A token-matched 409 without a UID is refused.
func TestA409WithAMatchingDurableTokenRequiresAUID(t *testing.T) {
	c, sends, _ := submissionCreate(
		submissionAnswer(http.StatusConflict, conflictV14("CONFLICT_DUPLICATE")),
		createLookup{found: true, token: "t"})
	c.key.durableToken = true
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made.id != "" || made.uid != "" {
		t.Fatalf("outcome %v, made %+v, want a refusal with nothing adopted", outcome, made)
	}
	if *sends != 1 {
		t.Errorf("creates sent = %d, want 1", *sends)
	}
	if errs := diags.Errors(); len(errs) != 1 || !strings.Contains(errs[0].Detail(), "returned no UID") {
		t.Errorf("errors = %v, want the missing-UID refusal", errs)
	}
}

// A 409 on an object this create can show it made is adopted at once. busy
// waits out a refusal that made nothing, and this create landed, so what it
// depends on isn't read before the adoption.
func TestA409OnThisCreatesOwnObjectIsAdoptedWithoutWaiting(t *testing.T) {
	c, sends, _ := submissionCreate(
		submissionAnswer(http.StatusConflict, conflictV14("CONFLICT_DUPLICATE")),
		createLookup{found: true, token: "t", uid: "u1"})
	waited := 0
	c.busy = newBusyRetry("createSecurityGroup", waitConfig{Interval: time.Millisecond}, dependency{
		name: `the security group "g1"`, busy: []string{"deleting"},
		state: func(context.Context) (string, bool, error) {
			waited++
			return "active", true, nil
		},
	})
	outcome, made, diags := c.run(context.Background())
	if outcome != createDone || made.uid != "u1" || diags.HasError() {
		t.Fatalf("outcome %v, made %+v, diags %v, want this create's own object adopted", outcome, made, summaries(diags))
	}
	if *sends != 1 || waited != 0 {
		t.Errorf("sends %d, reads of what the create depends on %d, want one send and no read", *sends, waited)
	}
}

// A kind that carries a create token is shown to be this create's by the
// token alone. The ID derived from it doesn't stand in for it, so an object
// found under that ID without the token is refused, and the refusal says what
// it lacks.
func TestADerivedIDDoesNotStandInForTheCreateToken(t *testing.T) {
	c, _, _ := submissionCreate(submissionAnswer(http.StatusConflict, idTaken), createLookup{found: true, uid: "u1"})
	c.key.derived, c.key.durableToken = true, true
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made.id != "" {
		t.Fatalf("outcome %v, made %+v, want a refusal with nothing made", outcome, made)
	}
	const why = "since it carries no create token, so it cannot exactly match the `create_token` this configuration supplied, so it is not taken over."
	if errs := diags.Errors(); len(errs) != 1 || !strings.Contains(errs[0].Detail(), why) {
		t.Errorf("errors = %v, want one that says %q", errs, why)
	}
}

// TestA409UnderADerivedIDIsAdoptedAndSaysWhy checks that the warning
// identifies the derived ID as proof of ownership for a resource without tags.
func TestA409UnderADerivedIDIsAdoptedAndSaysWhy(t *testing.T) {
	c, _, _ := submissionCreate(submissionAnswer(http.StatusConflict, idTaken), createLookup{found: true, uid: "u1"})
	c.key = createKey{id: c.key.id, derived: true, durableToken: true}
	outcome, made, diags := c.run(context.Background())
	if outcome != createDone || made.uid != "u1" || diags.HasError() {
		t.Fatalf("outcome %v, made %+v, diags %v, want the derived id adopted", outcome, made, summaries(diags))
	}
	const want = `The create for cluster "tf-0123456789abcdef" answered 409. Reading it back found it, and ` +
		"its id is the one derived from the configured create token and scope, so this apply carries on with it rather than creating another."
	if warned := diags.Warnings(); len(warned) != 1 || warned[0].Detail() != want {
		t.Errorf("warnings = %v, want one that says:\n%s", warned, want)
	}
}
