package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// submissionAnswer is a create answer with a status and a JSON error body.
func submissionAnswer(status int, body string) createAnswer {
	return createAnswer{
		resp: &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)),
		},
		body: []byte(body),
	}
}

// submissionCreate is a cluster create under a generated id whose sends all
// get answer and whose reads all get lookup. It counts both.
func submissionCreate(answer createAnswer, lookup createLookup) (*convergingCreate, *int, *int) {
	sends, reads := 0, 0
	c := &convergingCreate{
		key:  createKey{id: generatedIDPrefix + "0123456789abcdef", generated: true, token: "t"},
		kind: "cluster", what: "create the cluster", resourceName: "k0rdent_kubernetes_cluster",
		importID: func(id string) string { return id },
		send:     func(context.Context) createAnswer { sends++; return answer },
		lookup:   func(context.Context, string) createLookup { reads++; return lookup },
	}
	return c, &sends, &reads
}

func summaries(diags diag.Diagnostics) []string {
	var out []string
	for _, d := range diags {
		out = append(out, d.Summary())
	}
	return out
}

// A lost answer whose id keeps reading as absent is sent createAttempts times
// in all, then reported, with nothing to record.
func TestALostAnswerIsSentAtMostCreateAttemptsTimes(t *testing.T) {
	c, sends, _ := submissionCreate(createAnswer{err: errors.New("connection reset")}, createLookup{})
	outcome, made, diags := c.run(context.Background())
	if outcome != createFailed || made.id != "" || !diags.HasError() {
		t.Errorf("outcome %v, made %+v, diags %v, want a failure with nothing made", outcome, made, summaries(diags))
	}
	if *sends != createAttempts {
		t.Errorf("creates sent = %d, want %d", *sends, createAttempts)
	}
}

// A send cut short by the run's own interrupt isn't read back, since the read
// would fail the same way. A generated id is left unconfirmed, and the error
// doesn't claim a read was tried.
func TestAnInterruptedCreateIsNotReadBack(t *testing.T) {
	c, sends, reads := submissionCreate(createAnswer{err: context.Canceled}, createLookup{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outcome, made, diags := c.run(ctx)
	if outcome != createUnconfirmed || made.id != c.key.id {
		t.Errorf("outcome %v, made %+v, want unconfirmed under %q", outcome, made, c.key.id)
	}
	if *sends != 1 || *reads != 0 {
		t.Errorf("sends %d, reads %d, want one send and no read", *sends, *reads)
	}
	for _, d := range diags.Errors() {
		if strings.Contains(d.Detail(), "back to see whether it landed") {
			t.Errorf("the error claims a read back: %s", d.Detail())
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

// A gateway error whose read back fails leaves a generated id unconfirmed, so
// the next run reads it back rather than creating another.
func TestAGatewayErrorWhoseReadBackFailsLeavesAGeneratedIDUnconfirmed(t *testing.T) {
	c, sends, _ := submissionCreate(
		submissionAnswer(http.StatusBadGateway, `{"error":{"code":502,"message":"bad gateway"}}`),
		createLookup{err: errors.New("read timed out")})
	outcome, made, diags := c.run(context.Background())
	if outcome != createUnconfirmed || made.id != c.key.id || *sends != 1 {
		t.Errorf("outcome %v, made %+v, sends %d, want one send left unconfirmed under %q",
			outcome, made, *sends, c.key.id)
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
