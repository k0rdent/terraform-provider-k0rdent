package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// hostile carries what a terminal acts on rather than prints: a bare ESC, an
// OSC title rewrite ended by BEL, a CSI colour, DEL and the one-byte C1 CSI.
// encoding/json decodes `\u001b` in a body to the raw byte, so a platform
// answer can put any of these in a field the provider quotes.
const hostile = "a\x1bb \x1b]0;x\x07 \x1b[31mred \x7f \u009b2J\rz"

// assertNoControlRunes fails for any control character a diagnostic would
// hand to a terminal. Newline and tab are layout, and stay.
func assertNoControlRunes(t *testing.T, diags diag.Diagnostics) {
	t.Helper()
	if len(diags) == 0 {
		t.Fatal("no diagnostic was added")
	}
	for _, d := range diags {
		for field, text := range map[string]string{"summary": d.Summary(), "detail": d.Detail()} {
			for _, r := range text {
				if unicode.IsControl(r) && r != '\n' && r != '\t' {
					t.Errorf("%s carries control character %U:\n%q", field, r, text)
					break
				}
			}
		}
		// The text is shown escaped, not dropped, so it can still be quoted
		// in a support ticket.
		if !strings.Contains(d.Detail(), `\x1b`) {
			t.Errorf("detail does not show the escape visibly:\n%q", d.Detail())
		}
	}
}

func hostileResponse(t *testing.T, status int, body any) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, hostile),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
	return resp, raw
}

func TestPlatformTextInAnAPIErrorIsEscaped(t *testing.T) {
	t.Parallel()
	resp, body := hostileResponse(t, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{
		"code": 422, "message": hostile, "reason": hostile, "requestId": hostile,
		"details": []any{map[string]any{
			"reason": "QUOTA_EXCEEDED",
			"metadata": map[string]any{
				"dimension": hostile, "requested": 2, "admissible": 1, "bindingScope": hostile,
				"scopes": []any{map[string]any{"scope": hostile, "targetId": hostile, "limit": 1, "used": 1}},
			},
		}},
	}})
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", resp, body, nil)
	assertNoControlRunes(t, diags)
}

// A 2xx the caller did not expect is quoted by its status line and content
// type, and the body never.
func TestAnUnreadableAnswerIsEscaped(t *testing.T) {
	t.Parallel()
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 " + hostile,
		Header: http.Header{"Content-Type": []string{hostile}}}
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", resp, []byte(hostile), nil)
	assertNoControlRunes(t, diags)
}

func TestATransportErrorIsEscaped(t *testing.T) {
	t.Parallel()
	var diags diag.Diagnostics
	addAPIError(&diags, "create the cluster", nil, nil, errors.New(hostile))
	assertNoControlRunes(t, diags)
}

func TestPoolAndFingerprintReadErrorsAreEscaped(t *testing.T) {
	client, err := k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(
		func(*http.Request) (*http.Response, error) { return nil, errors.New(hostile) })))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("instance group pools", func(t *testing.T) {
		pools := func(ids ...string) types.Map {
			entries := map[string]instanceGroupPoolModel{}
			for _, id := range ids {
				entries[id] = instanceGroupPoolModel{Size: types.Int64Value(1)}
			}
			value, diags := types.MapValueFrom(context.Background(), instanceGroupPoolObjectType(), entries)
			if diags.HasError() {
				t.Fatal(diags)
			}
			return value
		}
		r := &instanceGroupResource{meta: &Meta{Client: client}}
		_, diags := r.scaleUp(context.Background(), clusterTarget{region: "test", project: "test"}, "g1",
			instanceGroupModel{NodePool: pools("workers", "added")}, instanceGroupModel{NodePool: pools("workers")})
		assertNoControlRunes(t, diags)
	})

	t.Run("SSH fingerprints", func(t *testing.T) {
		diags := holdPlatformFingerprints(context.Background(), &Meta{Client: client}, memPrivate{}, opsWithRefs(t, credA), true)
		assertNoControlRunes(t, diags)
	})
}

// A cluster's `stateMessage` reaches the console through a wait's error.
func TestAClusterStateMessageIsEscaped(t *testing.T) {
	t.Parallel()
	message := hostile
	failed := k0rdent.ClusterStateFailed
	err := fmt.Errorf("the cluster is failed%s", clusterStates.detail(k0rdent.Cluster{State: &failed, StateMessage: &message}))
	var diags diag.Diagnostics
	addWaitError(&diags, "Could not create the cluster", err)
	assertNoControlRunes(t, diags)
}

func TestAKubeconfigFailureReasonIsEscaped(t *testing.T) {
	t.Parallel()
	p := &kubeconfigPlatform{withheld: 1 << 30, clusterState: "active", issueFailed: true,
		failureReason: hostile, window: 50 * time.Millisecond}
	_, diags := openTestKubeconfig(t, p, time.Hour)
	assertNoControlRunes(t, diags)
}

func TestAFailedClusterStateMessageOnAKubeconfigIsEscaped(t *testing.T) {
	t.Parallel()
	p := &kubeconfigPlatform{withheld: 1 << 30, clusterState: "failed", stateMessage: hostile,
		window: 50 * time.Millisecond}
	_, diags := openTestKubeconfig(t, p, time.Hour)
	assertNoControlRunes(t, diags)
}

// Escaping runs after redaction, so a secret is still found and replaced, and
// a credential that itself carries a control character is not split by it.
func TestEscapingKeepsRedaction(t *testing.T) {
	t.Setenv(EnvVar(envClientSecret), "s3cr\x1bt")
	got := redactDiagnosticText("echoed s3cr\x1bt and Bearer abc.def\x07")
	if strings.Contains(got, "s3cr") || strings.Contains(got, "abc.def") {
		t.Errorf("a credential survived: %q", got)
	}
	want := `echoed [REDACTED] and Bearer [REDACTED]\a`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A destroy warning quotes the addresses a grant resolved to and the store's
// ID, both written by the platform.
func TestADestroyWarningIsEscaped(t *testing.T) {
	t.Parallel()
	report := grantReport{"ig-a": {
		state:     string(k0rdent.FileStoreConsumerStatusStateActive),
		addresses: []string{"10.0.0.1", hostile},
	}}
	assertNoControlRunes(t, report.destroyWarning("fs-"+hostile))
}

// A line or paragraph separator starts a new line in some terminals and
// editors, and a bidi override reorders what follows it, so a message could
// pass for another line or show text other than it holds. Neither is a
// control character, so each is escaped by its class: Zl, Zp and Cf.
func TestSeparatorsAndFormatCharactersAreEscaped(t *testing.T) {
	const text = "a\u2028b\u2029c\u202edcba\u2066d\u200be\nf\tg"
	for name, got := range map[string]string{"escapeControl": escapeControl(text), "oneLine": oneLine(text)} {
		for _, r := range got {
			if unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf) {
				t.Errorf("%s left %U in %q", name, r, got)
			}
		}
		for _, want := range []string{"\\u2028", "\\u2029", "\\u202e", "\\u2066", "\\u200b"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s doesn't show %s: %q", name, want, got)
			}
		}
	}
	if got := escapeControl(text); !strings.Contains(got, "e\nf\tg") {
		t.Errorf("escapeControl lost its layout: %q", got)
	}
	if got := oneLine(text); strings.ContainsAny(got, "\n\t") {
		t.Errorf("oneLine kept a newline or tab: %q", got)
	}
}

// A 2xx the caller couldn't read is reported by its status and content type,
// never its body. A successful answer is where a platform puts what it shows
// once, a signing secret for one, and a diagnostic reaches the console,
// TF_LOG and a CI log.
func TestASuccessfulAnswerIsNeverQuoted(t *testing.T) {
	t.Parallel()
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
		Header: http.Header{"Content-Type": []string{"text/plain"}}}
	var diags diag.Diagnostics
	addAPIError(&diags, "create the webhook subscription", resp,
		[]byte(`{"id":"x","signing_secret":"whsec_leaked_value"}`), nil)
	if !diags.HasError() {
		t.Fatal("an unreadable 2xx reported no error")
	}
	detail := diags.Errors()[0].Detail()
	if strings.Contains(detail, "whsec_leaked_value") || strings.Contains(detail, "signing_secret") {
		t.Errorf("the diagnostic quotes the body: %q", detail)
	}
	if !strings.Contains(detail, "200") || !strings.Contains(detail, "text/plain") {
		t.Errorf("the diagnostic doesn't name the status and content type: %q", detail)
	}
}

// Text the platform writes, a display name, a tag key, a kubeconfig's CA
// path, reaches the terminal through these builders, so an escape sequence in
// it has to arrive escaped.
func TestPlatformTextReachesWarningsEscaped(t *testing.T) {
	const esc = "\x1b]0;pwn\x07"
	tags, _ := types.MapValueFrom(context.Background(), types.StringType, map[string]string{"k" + esc: "v"})
	kubeconfig := "apiVersion: v1\nkind: Config\ncurrent-context: c\ncontexts:\n- name: c\n  context: {cluster: x, user: u}\n" +
		"clusters:\n- name: x\n  cluster: {server: \"https://h\", certificate-authority: \"/x\\e]0;pwn\\a\"}\n" +
		"users:\n- name: u\n  user: {token: t}\n"
	_, warnings, _ := parseKubeconfigDetails(kubeconfig, false)
	for name, text := range map[string]string{
		"list display name":          displayName(ptr("a"+esc+"b"), "c1"),
		"describeTags key":           describeTags(tags),
		"kubeconfig CA file warning": strings.Join(warnings, "\n"),
	} {
		if text == "" || strings.ContainsAny(text, "\x1b\x07") {
			t.Errorf("%s: %q", name, text)
		}
	}
}

// The region list is platform text too, and the no-region error names its
// ids.
func TestTheNoRegionErrorEscapesTheRegionList(t *testing.T) {
	api := &regionsAPI{regions: []map[string]any{region("r1\x1b]0;pwn\x07", true), region("r2\nWarning: x", true)}}
	resp := planProject(t, regionsMeta(t, api, ""), nil, nil)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project with no region planned")
	}
	if d := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(d, "r1") || strings.ContainsAny(d, "\x1b\x07\n") {
		t.Errorf("detail = %q", d)
	}
}

// A list result's name is one line, and its id half is platform text too.
func TestAListResultNameStaysOneEscapedLine(t *testing.T) {
	for _, c := range []struct {
		display *string
		id      string
	}{
		{ptr("web\nWarning: fake"), "c1"},
		{ptr("a\tb"), "c1"},
		{nil, "c\n1"},
		{ptr("ok"), "c\x1b]0;pwn\x07"},
	} {
		if got := displayName(c.display, c.id); strings.ContainsAny(got, "\n\t\x1b\x07") {
			t.Errorf("displayName(%v, %q) = %q", deref(c.display), c.id, got)
		}
	}
}
