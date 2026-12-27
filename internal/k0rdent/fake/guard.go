package fake

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const wantClientID = "sa-terraform-provider@vendor.iam"

const projectClientID = "sa-terraform-provider-project@demo.iam"

const defaultTokenLifetime = 15 * time.Minute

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
	issued              *issuedTokens
}

type accessGrant struct {
	scope   principal
	expires time.Time
}

type issuedTokens struct {
	lifetime time.Duration
	mu       sync.Mutex
	live     map[string]accessGrant
}

func (i *issuedTokens) mint(scope principal) (string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	token := "fake-access-token-" + hex.EncodeToString(random[:])
	now := time.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	maps.DeleteFunc(i.live, func(_ string, grant accessGrant) bool { return !grant.expires.After(now) })
	i.live[token] = accessGrant{scope: scope, expires: now.Add(i.lifetime)}
	return token, nil
}

func (i *issuedTokens) authenticate(header string) (principal, bool) {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return principal{}, false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	grant, ok := i.live[token]
	return grant.scope, ok && grant.expires.After(time.Now())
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
func (rs runSecrets) write(path, credentialMarker string) (err error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	f, err := root.OpenFile(filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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
FAKE_SERVICE_ACCOUNT_CREDENTIAL_MARKER='%s'
`, wantClientID, rs.ClientSecret, rs.ClientSecretNext, rs.APIKey, rs.OwnerToken,
		projectClientID, rs.ProjectClientSecret, credentialMarker)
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
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err == nil && mediaType == "application/x-www-form-urlencoded" {
			rejectFormMint(w, r)
			return
		}
		rs.mintWith(account, w, r)
	}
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
	var scope principal
	switch grant["grant_type"] {
	case "client_credentials":
		secret := str("client_secret")
		run := same(str("client_id"), wantClientID) &&
			(same(secret, rs.ClientSecret) || same(secret, rs.ClientSecretNext))
		if same(str("client_id"), projectClientID) && same(secret, rs.ProjectClientSecret) {
			run, token, scope = true, rs.ProjectAccessToken, projectPrincipal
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

	rs.writeMintedToken(w, token, scope)
}

func (rs runSecrets) writeMintedToken(w http.ResponseWriter, token string, scope principal) {
	lifetime := defaultTokenLifetime
	if rs.issued != nil {
		var err error
		token, err = rs.issued.mint(scope)
		if err != nil {
			apiError(w, http.StatusInternalServerError, "INTERNAL", "could not mint a fake access token")
			return
		}
		lifetime = rs.issued.lifetime
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   int64(lifetime / time.Second),
	})
}

// The fake runs with kubelogin support disabled. The form endpoint still
// answers with the OAuth error for that mode.
func rejectFormMint(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
	case "authorization_code", "refresh_token":
		if _, _, ok := r.BasicAuth(); ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="token"`)
		}
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

func writeOAuthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, status, map[string]any{"error": code})
}

func bearer(token string) string { return "Bearer " + token }

func (rs runSecrets) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := rs.authenticate(r.Header.Get("Authorization"))
		if !ok {
			apiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "missing or unrecognised bearer token")
			return
		}
		if scope != (principal{}) {
			r = r.WithContext(context.WithValue(r.Context(), principalKey{}, scope))
		}
		next(w, r)
	}
}

func (rs runSecrets) authenticate(header string) (principal, bool) {
	if rs.issued != nil {
		return rs.issued.authenticate(header)
	}
	switch {
	case same(header, bearer(rs.AccessToken)):
		return principal{}, true
	case same(header, bearer(rs.ProjectAccessToken)):
		return projectPrincipal, true
	default:
		return principal{}, false
	}
}

func (rs runSecrets) ownerControl(shutdown func(context.Context)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !same(r.Header.Get("Authorization"), bearer(rs.OwnerToken)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if shutdown != nil {
			w.WriteHeader(http.StatusAccepted)
			shutdown(r.Context())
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
