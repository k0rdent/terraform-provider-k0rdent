package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const wantClientID = "sa-terraform-provider@vendor.iam"

const projectClientID = "sa-terraform-provider-project@demo.iam"

var projectPrincipal = principal{org: demoOrg, project: "demo"}

type principal struct{ org, project string }

type principalKey struct{}

func scopedTo(r *http.Request) principal {
	if p, ok := r.Context().Value(principalKey{}).(principal); ok {
		return p
	}
	return principal{}
}

func (p principal) sees(org, project string) bool {
	return p.project == "" || (p.org == org && p.project == project)
}

func (p principal) seesOrganization(org string) bool {
	return p.project == "" || p.org == org
}

func scopedToProject(w http.ResponseWriter, r *http.Request) bool {
	p := scopedTo(r)
	if p.project == "" {
		return false
	}
	org, project := r.PathValue("orgId"), r.PathValue("project")
	if org == "" && (project == "" || project == p.project) {
		return false
	}
	writeBody(w, http.StatusForbidden, errorBody{Error: errorFields{
		Code: http.StatusForbidden, Message: "forbidden", RequestID: fakeRequestID,
	}})
	return true
}

type runSecrets struct {
	ClientSecret        string
	ClientSecretNext    string
	APIKey              string
	AccessToken         string
	ProjectClientSecret string
	ProjectAccessToken  string
	OwnerToken          string
}

func newRunSecrets() (runSecrets, error) {
	var rs runSecrets
	for _, f := range []struct {
		into   *string
		prefix string
	}{
		{&rs.ClientSecret, "k0r_fake_secret_"},
		{&rs.ClientSecretNext, "k0r_fake_secret_after_rotation_"},
		{&rs.APIKey, "k0r_fake_api_key_"},
		{&rs.AccessToken, "fake-access-token-"},
		{&rs.ProjectClientSecret, "k0r_fake_secret_project_"},
		{&rs.ProjectAccessToken, "fake-access-token-project-"},
		{&rs.OwnerToken, ""},
	} {
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return runSecrets{}, fmt.Errorf("read random bytes: %w", err)
		}
		*f.into = f.prefix + hex.EncodeToString(b[:])
	}
	return rs, nil
}

// O_EXCL: a file already there may be another user's, or their symlink.
func (rs runSecrets) write(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, `# Written by internal/tools/fakeapi for one run. Only the fake accepts these.
FAKE_CLIENT_ID='%s'
FAKE_CLIENT_SECRET='%s'
FAKE_CLIENT_SECRET_NEXT='%s'
FAKE_API_KEY='%s'
FAKE_OWNER_TOKEN='%s'
FAKE_PROJECT_CLIENT_ID='%s'
FAKE_PROJECT_CLIENT_SECRET='%s'
`, wantClientID, rs.ClientSecret, rs.ClientSecretNext, rs.APIKey, rs.OwnerToken,
		projectClientID, rs.ProjectClientSecret)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func same(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func guard(port string, next http.Handler) http.Handler {
	allowed := map[string]bool{}
	for _, host := range []string{"127.0.0.1", "localhost", "::1"} {
		allowed[net.JoinHostPort(host, port)] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed[strings.ToLower(r.Host)] {
			http.Error(w, "this fake serves only its own loopback address", http.StatusForbidden)
			return
		}
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Mode") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			http.Error(w, "this fake does not serve browsers", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (rs runSecrets) minting(account func(clientID, secret string) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { rs.mintWith(account, w, r) }
}

func (rs runSecrets) mintWith(account func(clientID, secret string) bool, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		apiError(w, http.StatusBadRequest, "INVALID_REQUEST", "the mint must be anonymous")
		return
	}

	var grant map[string]any
	if err := json.NewDecoder(r.Body).Decode(&grant); err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_REQUEST", "the mint body is not JSON")
		return
	}
	str := func(key string) string {
		if s, ok := grant[key].(string); ok {
			return s
		}
		return ""
	}

	token := rs.AccessToken
	switch grant["grant_type"] {
	case "client_credentials":
		secret := str("client_secret")
		run := same(str("client_id"), wantClientID) &&
			(same(secret, rs.ClientSecret) || same(secret, rs.ClientSecretNext))
		if same(str("client_id"), projectClientID) && same(secret, rs.ProjectClientSecret) {
			run, token = true, rs.ProjectAccessToken
		}
		if !run && (account == nil || !account(str("client_id"), secret)) {
			apiError(w, http.StatusUnauthorized, "INVALID_CREDENTIAL", "unknown client id or secret")
			return
		}
	case "api_key":
		// Compared exactly: a prefix test would accept any key starting `k0r_`.
		if !same(str("api_key"), rs.APIKey) {
			apiError(w, http.StatusUnauthorized, "INVALID_CREDENTIAL", "unknown api key")
			return
		}
	default:
		apiError(w, http.StatusBadRequest, "INVALID_REQUEST",
			fmt.Sprintf("unsupported grant_type %v", grant["grant_type"]))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   int((15 * time.Minute).Seconds()),
	})
}

func bearer(token string) string { return "Bearer " + token }

func (rs runSecrets) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		switch {
		case same(got, bearer(rs.AccessToken)):
			next(w, r)
		case same(got, bearer(rs.ProjectAccessToken)):
			next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, projectPrincipal)))
		default:
			apiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "missing or unrecognised bearer token")
		}
	}
}

func (rs runSecrets) ownerControl(shutdown func()) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !same(r.Header.Get("Authorization"), bearer(rs.OwnerToken)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if shutdown != nil {
			w.WriteHeader(http.StatusAccepted)
			shutdown()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (rs runSecrets) owner(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !same(r.Header.Get("Authorization"), bearer(rs.OwnerToken)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
