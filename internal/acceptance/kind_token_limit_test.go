package acceptance

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindclients"
)

const (
	tokenPath = "/v1/regions/global/auth/token"
	// kindProjectClients is set when the stack has accounts to share, so no
	// other command waits for a token.
	kindProjectClients = "REAL_API_PROJECT_CLIENTS"
)

// meetTokenLimit uses up the account's tokens for this minute, so the next
// Terraform command is refused one and has to wait. The function it returns
// fails unless that happened and the command then got its token. A release run
// on kind shares its other commands between accounts and never reaches the
// limit, so this is where the real API's refusal is tested.
func (p *pipelineRun) meetTokenLimit() (met func()) {
	p.t.Helper()
	if !realAPI || os.Getenv(kindProjectClients) == "" {
		return func() {}
	}
	p.addEnv(kindclients.Fixed, "1")
	spendTokens(p.t)
	start := p.recorder.mark()
	return func() {
		p.t.Helper()
		p.addEnv(kindclients.Fixed, "0")
		if !tokenRefusedThenGiven(p.recorder.snapshot()[start:]) {
			p.t.Fatal("the command after the token limit didn't get a 429 and then a token")
		}
		p.t.Log("the API refused a token with 429, and the provider waited and got one")
	}
}

func tokenRefusedThenGiven(rows []pipelineRequest) bool {
	refused := false
	for _, row := range rows {
		if row.path != tokenPath {
			continue
		}
		if refused && row.status == http.StatusOK {
			return true
		}
		refused = refused || row.status == http.StatusTooManyRequests
	}
	return false
}

func spendTokens(t *testing.T) {
	t.Helper()
	grant, err := realHarnessGrant()
	if err != nil {
		t.Fatal(err)
	}
	payload := mustJSON(t, grant)
	const most = 20
	for range most {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+tokenPath, bytes.NewReader([]byte(payload)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := harnessHTTP.Do(req)
		if err != nil {
			t.Fatal(strings.ReplaceAll(err.Error(), string(payload), ""))
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			return
		}
	}
	t.Fatalf("the API gave one account %d tokens in a row, so nothing here tests its limit", most)
}

func TestTokenRefusedThenGiven(t *testing.T) {
	t.Parallel()
	row := func(path string, status int) pipelineRequest { return pipelineRequest{path: path, status: status} }
	for _, tc := range []struct {
		name string
		rows []pipelineRequest
		want bool
	}{
		{"refused, then given", []pipelineRequest{row(tokenPath, 429), row(tokenPath, 429), row(tokenPath, 200)}, true},
		{"never refused", []pipelineRequest{row(tokenPath, 200), row(tokenPath, 200)}, false},
		{"refused after the token", []pipelineRequest{row(tokenPath, 200), row(tokenPath, 429)}, false},
		{"never given", []pipelineRequest{row(tokenPath, 429), row("/other", 200)}, false},
	} {
		if got := tokenRefusedThenGiven(tc.rows); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}
