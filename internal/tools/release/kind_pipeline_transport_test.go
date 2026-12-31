package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

var kindFixtureSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type kindFixtureTarget struct {
	Gateway    string `json:"gateway"`
	Context    string `json:"context"`
	Region     string `json:"region"`
	Project    string `json:"project"`
	UID        string `json:"cluster_uid"`
	auth, mock string
}

func readKindFixtureTarget(e env) (kindFixtureTarget, error) {
	gateway, err := url.Parse(e["K0RDENT_ENDPOINT"])
	if err != nil || !kindGatewayEndpoint(gateway) {
		return kindFixtureTarget{}, errors.New("K0RDENT_ENDPOINT must be an explicit loopback kind gateway with a port from 8000 to 65345")
	}
	port, err := strconv.Atoi(gateway.Port())
	if err != nil {
		return kindFixtureTarget{}, fmt.Errorf("K0RDENT_ENDPOINT has an invalid port: %w", err)
	}
	kube, region, project := e["REAL_API_KUBE_CONTEXT"], e["K0RDENT_REGION"], e["K0RDENT_PROJECT"]
	if !strings.HasPrefix(kube, "kind-") || len(kube) == len("kind-") || !kindFixtureSlug.MatchString(kube) {
		return kindFixtureTarget{}, errors.New("REAL_API_KUBE_CONTEXT must explicitly name a kind- context")
	}
	if !kindFixtureSlug.MatchString(region) || !kindFixtureSlug.MatchString(project) {
		return kindFixtureTarget{}, errors.New("the kind fixture needs an explicit region and project")
	}
	return kindFixtureTarget{
		Gateway: gateway.String(), Context: kube, Region: region, Project: project,
		auth: kindFixtureURL(gateway.Hostname(), port+83),
		mock: kindFixtureURL(gateway.Hostname(), port+190),
	}, nil
}

func kindFixtureURL(host string, port int) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func kindFixtureAuthCallbackMatches(expected, callback string) bool {
	want, wantErr := url.Parse(expected + "/v1/regions/global/auth/callback")
	got, gotErr := url.Parse(callback)
	return wantErr == nil && gotErr == nil && sameKindOrigin(want, got) &&
		got.RawQuery == "" && got.Fragment == "" && got.EscapedPath() == want.EscapedPath()
}

func sameKindOrigin(want, got *url.URL) bool {
	return kindFixtureLoopback(want) && kindFixtureLoopback(got) && got.User == nil &&
		got.Scheme == want.Scheme && got.Port() == want.Port()
}

func (k *kindFixtureTarget) validate(ctx context.Context, e env) error {
	return k.validateCluster(func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", k.Context}, args...)...)
		cmd.Env = e.List()
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	})
}

func (k *kindFixtureTarget) validateCluster(kubectl func(...string) (string, error)) error {
	server, err := kubectl("config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	u, parseErr := url.Parse(server)
	if err != nil || parseErr != nil || u.Scheme != "https" || !kindFixtureLocalHost(u.Hostname()) {
		return errors.New("the selected Kubernetes context must point at a loopback kind API server")
	}
	marker, err := kubectl("get", "configmap", "real-api-kind-setup", "-n", "default", "-o", "jsonpath={.data.made-by}")
	if err != nil || marker != "make real-api-stack" {
		return errors.New("the selected kind cluster was not made by make real-api-stack")
	}
	namespace, err := kubectl("get", "deployment", "-A", "--field-selector", "metadata.name=workflow-worker", "-o",
		`jsonpath={range .items[*]}{.metadata.namespace}{"\n"}{end}`)
	if err != nil || !kindFixtureSlug.MatchString(namespace) {
		return errors.New("the selected kind cluster must have one workflow worker deployment")
	}
	mode, err := kubectl("get", "configmap", "workflow-config", "-n", namespace, "-o", "jsonpath={.data.MOCK_MODE}")
	if err != nil || mode != "true" {
		return errors.New("the kind workflow worker must explicitly use MOCK_MODE=true")
	}
	replicas, err := kubectl("get", "deployment", "workflow-worker", "-n", namespace, "-o", "jsonpath={.spec.replicas}/{.status.readyReplicas}")
	if err != nil || replicas != "1/1" {
		return errors.New("the kind fixture needs exactly one ready workflow worker replica")
	}
	callback, err := kubectl("get", "deployment", "auth", "-n", namespace, "-o",
		`jsonpath={.spec.template.spec.containers[0].env[?(@.name=="AUTH_CALLBACK_URL")].value}`)
	if err != nil || !kindFixtureAuthCallbackMatches(k.auth, callback) {
		return errors.New("the selected kind cluster's auth callback does not match the fixture gateway port")
	}
	uid, err := kubectl("get", "namespace", "kube-system", "-o", "jsonpath={.metadata.uid}")
	if err != nil || uid == "" {
		return errors.New("the kind cluster identity could not be read")
	}
	k.UID = uid
	return nil
}

type kindFixtureHTTP struct {
	client *http.Client
	token  string
}

func newKindFixtureHTTP() kindFixtureHTTP {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	return kindFixtureHTTP{client: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil || !kindFixtureLocalHost(host) {
				return nil, errors.New("kind fixture refused a non-loopback connection")
			}
			if host == loopbackHostname {
				host = "127.0.0.1"
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
		}},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (h kindFixtureHTTP) call(ctx context.Context, method, address string, value, result any) (int, string, error) {
	u, err := url.Parse(address)
	if err != nil || !kindFixtureLoopback(u) || u.User != nil {
		return 0, "", errors.New("kind fixture refused a non-loopback HTTP endpoint")
	}
	var body io.Reader
	if value != nil {
		raw, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return 0, "", marshalErr
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if result != nil && (method != http.MethodDelete || resp.StatusCode/100 != 2) {
		err = json.NewDecoder(resp.Body).Decode(result)
	}
	return resp.StatusCode, resp.Header.Get("Location"), err
}

// signin tries again while the stack gives no HTTP answer. kubectl's
// port-forward drops connections now and then and is restarted.
func (h *kindFixtureHTTP) signin(ctx context.Context, target kindFixtureTarget) error {
	err := h.signinOnce(ctx, target)
	testwait.Retry(ctx, 30, 0, func(attempt int) (bool, time.Duration) {
		if attempt > 1 {
			err = h.signinOnce(ctx, target)
		}
		return !errors.Is(err, errKindFixtureNoAnswer), time.Second
	})
	return err
}

func (h *kindFixtureHTTP) signinOnce(ctx context.Context, target kindFixtureTarget) error {
	address, err := h.startSignin(ctx, target)
	if err != nil {
		return err
	}
	for hop := 0; hop < 5; hop++ {
		next, token, err := h.signinStep(ctx, target, address)
		switch {
		case err != nil:
			return err
		case token != "":
			h.token = token
			return nil
		default:
			address = next
		}
	}
	return errors.New("local kind sign-in returned no operator token")
}

func (h kindFixtureHTTP) startSignin(ctx context.Context, target kindFixtureTarget) (string, error) {
	var auth struct{ AuthorizationURL string }
	code, _, err := h.call(ctx, http.MethodPost, target.auth+"/v1/regions/global/auth/login/initiate", map[string]string{
		"email": "admin@kind.test", "redirectUri": "http://localhost:8083/auth/complete",
		"clientId": "operator-portal",
	}, &auth)
	if err != nil && code == 0 {
		return "", fmt.Errorf("local kind admin login: %w: %w", errKindFixtureNoAnswer, err)
	}
	if err != nil || code != http.StatusOK {
		return "", fmt.Errorf("local kind admin login returned HTTP %d: %v", code, err)
	}
	idp, err := url.Parse(auth.AuthorizationURL)
	if err != nil || !idp.IsAbs() {
		return "", errors.New("local kind auth did not return a mock IdP URL")
	}
	mock, err := url.Parse(target.mock)
	if err != nil || !kindFixtureLoopback(mock) {
		return "", errors.New("the kind mock IdP must use loopback")
	}
	idp.Scheme, idp.Host, idp.User = mock.Scheme, mock.Host, nil
	return idp.String(), nil
}

func (h kindFixtureHTTP) signinStep(ctx context.Context, target kindFixtureTarget, address string) (nextAddress, token string, err error) {
	code, location, err := h.call(ctx, http.MethodGet, address, nil, nil)
	if err != nil && code == 0 {
		return "", "", fmt.Errorf("local kind auth: %w: %w", errKindFixtureNoAnswer, err)
	}
	if err != nil || code/100 != 3 {
		return "", "", fmt.Errorf("local kind auth did not redirect (HTTP %d): %v", code, err)
	}
	next, err := url.Parse(location)
	if err != nil || !kindFixtureLoopback(next) || next.User != nil {
		return "", "", errors.New("local kind sign-in returned a non-loopback redirect")
	}
	if next.Path == "/auth/complete" && next.Port() == "8083" {
		fragment, err := url.ParseQuery(next.Fragment)
		if err != nil {
			return "", "", errors.New("local kind auth returned an invalid callback fragment")
		}
		if token := cmp.Or(fragment.Get("access_token"), next.Query().Get("access_token")); token != "" {
			return "", token, nil
		}
	}
	for _, endpoint := range []string{target.auth, target.mock} {
		want, parseErr := url.Parse(endpoint)
		if parseErr == nil && sameKindOrigin(want, next) {
			next.Host = want.Host
			return next.String(), "", nil
		}
	}
	return "", "", errors.New("local kind sign-in redirected outside the expected auth and mock ports")
}
