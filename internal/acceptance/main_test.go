// Package acceptance drives real Terraform against the local fake.
//
// Separate from the unit tests because it needs a control plane and a terraform
// binary, and separate from `make demo` because the demo tells one story end to
// end while this covers each resource's own lifecycle: create, an empty second
// plan, update, both import forms, and destroy.
package acceptance

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

var endpoint string

// fakeLogPath is the fake's request log for this run, for a test that has to
// see which requests the provider sent.
var fakeLogPath string

// Isolated catalogs share the same binary and request audits as the main fake.
var fakeOptions fakeserver.Options

// fakeOwnerToken is the fake's owner token for this run. It reads the fake's
// own store, which the provider's credentials can't.
var fakeOwnerToken string

const fakeCredentialMarkerEnv = "FAKE_SERVICE_ACCOUNT_CREDENTIAL_MARKER"

// fakeProjectCredential is the fake's second service account, bound to the
// project `demo` alone, for a test that has to show what such a credential
// can read. See useProjectCredential.
var fakeProjectCredential struct{ clientID, clientSecret string }

// realEnv is the provider's settings as the run found them, before the
// fake's replaced them, for the upgrade test against an endpoint that already
// exists.
var (
	realEnvNames = []string{provider.EnvVar("ENDPOINT"), provider.EnvVar("CLIENT_ID"), provider.EnvVar("CLIENT_SECRET"),
		provider.EnvVar("REGION"), provider.EnvVar("PROJECT"), provider.EnvVar("POLL_INTERVAL")}
	realEnv = map[string]string{}
)

// protoV6 makes a provider for each Terraform command, as Terraform starts a
// plugin process for each. One shared across the suite would carry one test's
// default_tags into another test running beside it.
var protoV6 = map[string]func() (tfprotov6.ProviderServer, error){
	provider.ProviderTypeName: func() (tfprotov6.ProviderServer, error) {
		server, err := providerserver.NewProtocol6WithError(provider.New("acc")())()
		if err != nil {
			return nil, err
		}
		return provider.WrapProtocolServer(server), nil
	},
}

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	// `-sweep` runs the sweepers against whatever API the environment names
	// and nothing else: no fake, no tests. terraform-plugin-testing's own
	// TestMain does that and exits. See sweep_test.go.
	flag.Parse()
	if sweeping() {
		if hardwareSweepPath() != "" {
			if flag.Lookup("sweep-run").Value.String() != "" {
				fmt.Fprintln(os.Stderr, "-sweep-run cannot be used with a recorded sweep list")
				os.Exit(1)
			}
			if err := runSweepers(flag.Lookup("sweep").Value.String()); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
		resource.TestMain(m)
		return
	}
	if os.Getenv("TF_ACC") == "" {
		// Every resource.Test skips itself without it, so no control plane is
		// needed. The checks that do not want one still run.
		fmt.Println("acceptance: TF_ACC is not set, running only the checks that need no fake")
		os.Exit(runWithCLIProvider(m))
	}
	if os.Getenv("WALKTHROUGH_API_ONLY") == "1" && realAPIRequested() {
		fmt.Fprintln(os.Stderr, "acceptance: WALKTHROUGH_API_ONLY and ACC_REAL_CONFIRM cannot be set together")
		os.Exit(1)
	}
	if os.Getenv("AGAINST_FAKE") != "" && realAPIRequested() {
		fmt.Fprintln(os.Stderr, "acceptance: AGAINST_FAKE and ACC_REAL_CONFIRM cannot be set together")
		os.Exit(1)
	}
	if realAPIRequested() {
		if os.Getenv("UPGRADE_TEST") != "" && os.Getenv("UPGRADE_REAL") != "1" {
			fmt.Fprintln(os.Stderr, "acceptance: ACC_REAL_CONFIRM is set, so the upgrade would inherit the real acceptance endpoint. "+
				"Use UPGRADE_REAL=1 and UPGRADE_REAL_CONFIRM with make upgrade-test-real, or clear ACC_REAL_CONFIRM for make upgrade-test")
			os.Exit(1)
		}
		if err := configureRealAPI(); err != nil {
			fmt.Fprintln(os.Stderr, "acceptance:", err)
			os.Exit(1)
		}
		code, err := runReal(m)
		if err != nil {
			fmt.Fprintln(os.Stderr, "acceptance:", err)
			os.Exit(1)
		}
		os.Exit(code)
	}
	// The fake never recovers a failed object, so waiting out a recovery only
	// slows the suite.
	provider.ProvisionalFailureWindow = 2 * time.Second
	// The fake serves an offset page at the size asked for, as the contract
	// says, so the provider asks for two rows and a handful of objects is
	// more than one page.
	provider.OffsetPageLimit = 2
	if err := startMatrixRecord(); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance:", err)
		os.Exit(1)
	}
	code, err := run(m)
	if err == nil {
		err = finishMatrixRecord(code)
	}
	if err == nil {
		err = finishAttributeRecord(code)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func runWithCLIProvider(m *testing.M) int {
	defer acceptanceProviderBuild.cleanup()
	defer syntheticPoolGrowthBuild.cleanup()
	return m.Run()
}

func run(m *testing.M) (int, error) {
	// One 0700 directory with an unguessable name, for the binary and the trace
	// log. A guessable path can be pre-created as a symlink, and this harness
	// writes a binary there, marks it executable and runs it.
	scratch, mkErr := os.MkdirTemp("", "k0rdent-acc-")
	if mkErr != nil {
		return 0, fmt.Errorf("making a scratch directory: %w", mkErr)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	pipelineScratch = scratch

	bin, err := fakeserver.Build(scratch, nil)
	if err != nil {
		return 0, err
	}
	// The fake's request log is kept as well as shown, so gate S4 searches it as
	// well as the trace log.
	fakeLogPath = filepath.Join(scratch, "fake.log")
	fakeLog, logErr := os.OpenFile(fakeLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if logErr != nil {
		return 0, fmt.Errorf("opening the fake's log: %w", logErr)
	}
	defer func() { _ = fakeLog.Close() }()
	// The fake makes this run's credentials and writes them here, 0600, inside
	// the 0700 scratch directory. Nothing else accepts them.
	fakeOptions = fakeserver.Options{Bin: bin, Log: io.MultiWriter(os.Stderr, fakeLog), Owned: true}
	fake, err := startAcceptanceFake(scratch)
	if err != nil {
		return 0, err
	}
	defer func() {
		// Reaping too: Kill is what makes the wait return.
		if kerr := fake.Kill(); kerr != nil {
			fmt.Fprintln(os.Stderr, "acceptance: could not stop the fake:", kerr)
		}
	}()
	endpoint = fake.URL
	secrets := fake.Secrets
	if secrets[fakeCredentialMarkerEnv] == "" {
		return 0, errors.New("the fake did not provide its service-account credential marker")
	}
	fakeOwnerToken = secrets["FAKE_OWNER_TOKEN"]
	fakeProjectCredential.clientID = secrets["FAKE_PROJECT_CLIENT_ID"]
	fakeProjectCredential.clientSecret = secrets["FAKE_PROJECT_CLIENT_SECRET"]

	for _, k := range realEnvNames {
		if v, ok := os.LookupEnv(k); ok {
			realEnv[k] = v
		}
	}
	for k, v := range map[string]string{
		fakeCredentialMarkerEnv:          secrets[fakeCredentialMarkerEnv],
		provider.EnvVar("ENDPOINT"):      endpoint,
		provider.EnvVar("CLIENT_ID"):     secrets["FAKE_CLIENT_ID"],
		provider.EnvVar("CLIENT_SECRET"): secrets["FAKE_CLIENT_SECRET"],
		provider.EnvVar("REGION"):        accRegion,
		provider.EnvVar("PROJECT"):       accProject,
		// Loopback is exempt from the one-second floor. At the 10s default
		// every wait sleeps against a fake that settles in two reads.
		provider.EnvVar("POLL_INTERVAL"): "100ms",
	} {
		if err := os.Setenv(k, v); err != nil {
			return 0, err
		}
	}
	logPath, tfErr := setUpTerraformForMode(scratch, os.Getenv("WALKTHROUGH_API_ONLY") == "1")
	if tfErr != nil {
		return 0, tfErr
	}
	code := runWithCLIProvider(m)

	// Checked whether or not the suite passed: a leak is likeliest on an error
	// path, where messages get formatted.
	gateErr := assertNoSecretInLog(logPath, fakeLogPath)
	switch {
	case gateErr == nil:
	case errors.Is(gateErr, errNothingSearched):
		// Nothing reached either log. Under `-run` that is an honest "no
		// acceptance test executed" and not a finding. If the fake saw
		// traffic, Terraform did run and a missing trace log is a broken
		// harness rather than a quiet pass.
		if info, serr := os.Stat(fakeLogPath); serr == nil && info.Size() > 0 {
			fmt.Fprintln(os.Stderr, "acceptance: the fake served requests but no log was searchable")
			code = 1
		} else {
			fmt.Fprintln(os.Stderr, "acceptance: gate S4 had nothing to search, no acceptance test ran")
		}
	default:
		fmt.Fprintln(os.Stderr, "acceptance:", gateErr)
		code = 1
	}
	if !providerSentOnlyPublicRequests(fakeLogPath) {
		code = 1
	}
	if err := suiteOrphans.check(fake); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance:", err)
		code = 1
	}
	return code, nil
}

func startAcceptanceFake(dir string, with ...func(*fakeserver.Options)) (*fakeserver.Fake, error) {
	options := fakeOptions
	for _, set := range with {
		set(&options)
	}
	options.SecretsFile = filepath.Join(dir, "fake-secrets.env")
	options.URLFile = filepath.Join(dir, "fake-url")
	return fakeserver.Start(options)
}

func setUpTerraformForMode(scratch string, apiOnly bool) (string, error) {
	if apiOnly {
		return "", nil
	}
	return setUpTerraform(scratch)
}

// setUpTerraform points the CLI at the provider this suite serves and sends
// its TRACE log to a file in scratch, whose path it returns.
func setUpTerraform(scratch string) (string, error) {
	// terraform-plugin-testing names the provider under registry.terraform.io
	// unless told otherwise, and OpenTofu resolves the suite's configurations
	// to its own registry, so it wouldn't find the provider the suite serves.
	tofu, err := cliIsOpenTofu()
	if err != nil {
		return "", err
	}
	if tofu && os.Getenv(resource.EnvTfAccProviderHost) == "" {
		if err := os.Setenv(resource.EnvTfAccProviderHost, openTofuRegistry); err != nil {
			return "", err
		}
	}
	// TRACE is the level that carries request and response bodies, and the
	// token mint's body is the credential. Captured so the run can be searched
	// afterwards rather than trusted.
	logPath := filepath.Join(scratch, "trace.log")
	for k, v := range map[string]string{"TF_LOG": "trace", "TF_ACC_LOG_PATH": logPath} {
		if err := os.Setenv(k, v); err != nil {
			return "", err
		}
	}
	return logPath, nil
}

// providerSentOnlyPublicRequests reads every request in the fake's log but
// this harness's own and requires each to be an operation the contract marks
// public. The provider is tenant-facing, and this is the run-time evidence for
// that, as opposed to a lint rule that only says how the code was meant to be
// written. It covers what this suite drove and no other code path.
func providerSentOnlyPublicRequests(fakeLogPath string) bool {
	body, err := os.ReadFile(fakeLogPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance: could not read the fake's log:", err)
		return false
	}
	return auditVerdict(apiaudit.AuditProviderRequests(string(body)))
}

// auditVerdict is whether the audit passed, printing why. It's split out so
// the vacuous case can be tested without a run.
func auditVerdict(audit apiaudit.RequestAudit) bool {
	switch {
	case audit.Requests == 0 && audit.Harness == 0:
		// The same reasoning as gate S4: under `-run` nothing may have reached
		// the fake, which is not a finding.
		fmt.Fprintln(os.Stderr, "acceptance: the fake served no request, so there was nothing to check for visibility")
		return true
	case audit.Requests == 0:
		// The harness reached the fake and the provider didn't, or the audit
		// stopped seeing it. Either way it proved nothing, so it isn't a pass.
		fmt.Fprintf(os.Stderr, "acceptance: the fake served %d harness requests and none the audit could check, so it proves nothing\n", audit.Harness)
		return false
	}
	if err := audit.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance:", err)
		return false
	}
	fmt.Fprintf(os.Stderr, "acceptance: %s: %s\n", audit, strings.Join(audit.Public, ", "))
	return true
}

// secretNeedles are the values gate S4 searches for. `not-a-real-token` is the
// only one with a producer today: it is the kubeconfig body, which crosses the
// plugin protocol through the ephemeral resource. The others are kept as a
// tripwire for the day a logging transport or a wider fake log gives them one.
// The fake makes its secrets for each run, behind fixed prefixes, so the
// prefixes find one whichever run wrote it.
type secretNeedle struct{ kind, value string }

func secretNeedles() []secretNeedle {
	return []secretNeedle{
		{"client secret", os.Getenv(provider.EnvVar("CLIENT_SECRET"))},
		{"API key", os.Getenv(provider.EnvVar("API_KEY"))},
		{"bearer token", "fake-access-token"},         // the prefix of the bearer the fake mints
		{"kubeconfig credential", "not-a-real-token"}, // the credential inside the fake's kubeconfig
		{"client secret", "k0r_fake_secret_"},         // the prefix of the fake's client secrets
		{"API key", "k0r_fake_api_key_"},              // the prefix of the fake's API key
		// Every webhook signing secret this suite configures. Write-only
		// means Terraform never stores one, and this is where a log would
		// show it had.
		{"webhook signing secret", webhookSecretPrefix},
		// The prefix of every secret a service account credential is issued.
		// The provider seals it before state sees it, and nothing should ever
		// write it down in the clear.
		{"service account secret", os.Getenv(fakeCredentialMarkerEnv)},
	}
}

// errNothingSearched means every named log was absent or empty, so the gate
// proves nothing. Whether that is a failure depends on whether anything ran,
// which only the caller knows.
var errNothingSearched = errors.New("gate S4 searched no logs, so it proves nothing")

// assertNoSecretInLog is gate S4: no credential at any log level, TRACE
// included. Redaction covers diagnostics, and a diagnostic is not the only
// thing written down.
func assertNoSecretInLog(paths ...string) error {
	scanned := 0
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("could not read the log at %s: %w", path, err)
		}
		if len(body) == 0 {
			continue
		}
		scanned++
		for _, secret := range secretNeedles() {
			if secret.value == "" {
				continue
			}
			if bytes.Contains(body, []byte(secret.value)) {
				return fmt.Errorf("the %s appears in %s", secret.kind, path)
			}
		}
		if bytes.Contains(body, []byte("Authorization: Bearer ")) {
			return fmt.Errorf("an Authorization header value appears in %s", path)
		}
	}
	if scanned == 0 {
		return errNothingSearched
	}
	return nil
}

// harnessHTTP is how this suite calls the fake itself, for setup and to read
// what the provider left behind. It sends apiaudit.HarnessUserAgent, which is
// the one thing the request audit leaves out, so every other request in the
// fake's log is checked as the provider's.
var harnessHTTP = &http.Client{Transport: harnessTransport{base: provider.NewPlatformTransport()}}

// The harness has a pool of its own, as the provider does. On
// http.DefaultTransport, the httptest.Server.Close in state_migration_test.go
// would close this suite's idle connections under a request that had just
// picked one up.

// harnessTransport stamps apiaudit.HarnessUserAgent on every request this
// suite sends to the fake directly.
type harnessTransport struct{ base http.RoundTripper }

func (t harnessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("User-Agent", apiaudit.HarnessUserAgent)
	return t.base.RoundTrip(req)
}

func TestAPIOnlySetupSkipsTerraform(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("TF_ACC_TERRAFORM_PATH", "")
	callerLog := filepath.Join(t.TempDir(), "caller.log")
	t.Setenv("TF_ACC_LOG_PATH", callerLog)
	logPath, err := setUpTerraformForMode(t.TempDir(), true)
	if err != nil || logPath != "" {
		t.Fatalf("API-only setup = %q, %v, want no Terraform setup", logPath, err)
	}
	if got := os.Getenv("TF_ACC_LOG_PATH"); got != callerLog {
		t.Fatalf("API-only setup changed the caller's Terraform log from %q to %q", callerLog, got)
	}
}

// Gate S4's check has to be able to fail: a grep with no producer is not a
// gate. This plants each needle in a file and asserts the checker reports it,
// so the checker's own behaviour is verified whether or not a real run ever
// produces one.
// The visibility audit has to refuse a run where the fake saw traffic and
// none of it was checked, as gate S4 refuses a run it couldn't search.
func TestAuditVerdictRefusesAVacuousRun(t *testing.T) {
	t.Parallel()
	harness := `2026/10/10 12:00:00 GET /_harness/ready ua="` + apiaudit.HarnessUserAgent + `" auth=present`
	if auditVerdict(apiaudit.AuditProviderRequests(harness)) {
		t.Error("a log of only harness requests passed")
	}
	if !auditVerdict(apiaudit.AuditProviderRequests("")) {
		t.Error("an empty log, which is what `-run` with no acceptance test leaves, failed")
	}
	handBuilt := `2026/10/10 12:00:00 POST /v1/regions/global/organizations ua="Go-http-client/1.1" auth=present`
	if auditVerdict(apiaudit.AuditProviderRequests(harness + "\n" + handBuilt)) {
		t.Error("a hand-built createOrganization passed")
	}
	public := `2026/10/10 12:00:00 GET /v1/regions/us-texas-1/compute/cluster-types ua="terraform-provider-k0rdent/acc" auth=present`
	if !auditVerdict(apiaudit.AuditProviderRequests(harness + "\n" + public)) {
		t.Error("a public provider request beside a harness one failed")
	}
}

func TestGateS4CanFail(t *testing.T) {
	t.Setenv(provider.EnvVar("CLIENT_SECRET"), "planted-client-secret")
	marker := "planted-service-account-marker_"
	t.Setenv(fakeCredentialMarkerEnv, marker)
	t.Setenv(provider.EnvVar("API_KEY"), "planted-api-key")

	for _, needle := range []string{
		"planted-client-secret",
		marker + "issued-credential",
		"planted-api-key",
		"fake-access-token-0123",
		"not-a-real-token",
		"k0r_fake_secret_0123",
		"k0r_fake_api_key_0123",
		"Authorization: Bearer abc123",
	} {
		path := filepath.Join(t.TempDir(), "log")
		body := "a line before\n" + needle + "\na line after\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("writing the fixture: %v", err)
		}
		err := assertNoSecretInLog(path)
		if err == nil {
			t.Errorf("gate S4 passed a log containing %q", needle)
		} else {
			if strings.Contains(err.Error(), needle) {
				t.Errorf("gate S4 repeated the matched credential in its error: %v", err)
			}
			for _, configured := range []string{"planted-client-secret", "planted-api-key"} {
				if strings.Contains(err.Error(), configured) {
					t.Errorf("gate S4 exposed configured credential %q: %v", configured, err)
				}
			}
		}
	}

	// And it still passes a log with nothing in it.
	clean := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(clean, []byte("nothing to see\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if err := assertNoSecretInLog(clean); err != nil {
		t.Errorf("gate S4 failed a clean log: %v", err)
	}

	// An empty log proves nothing and must not read as a pass.
	empty := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	if err := assertNoSecretInLog(empty); err == nil {
		t.Error("gate S4 passed an empty log")
	}
	if err := assertNoSecretInLog(); err == nil {
		t.Error("gate S4 passed with no logs at all")
	}
}
