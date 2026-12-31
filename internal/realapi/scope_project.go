package realapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const scopeProjectAddress = "k0rdent_project.scope"

var scopeProjectID = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

type ScopeProject struct {
	api         *k0rdent.ClientWithResponses
	org, region string
	environment map[string]string
}

// scopePreflightTimeout covers a token and the permission reads. A busy kind
// stack has taken more than five seconds for the token alone.
const scopePreflightTimeout = 30 * time.Second

// PrepareScopeProject checks the permissions of the credential Terraform will use.
func PrepareScopeProject(ctx context.Context, environment map[string]string) (*ScopeProject, error) {
	ctx, cancel := context.WithTimeout(ctx, scopePreflightTimeout)
	defer cancel()
	endpoint := environment["K0RDENT_ENDPOINT"]
	id, secret := environment["K0RDENT_CLIENT_ID"], environment["K0RDENT_CLIENT_SECRET"]
	if id == "" || secret == "" || environment["K0RDENT_API_KEY"] != "" {
		return nil, errors.New("set the service account client ID and secret and leave K0RDENT_API_KEY unset")
	}
	credential := k0rdent.NewServiceAccountCredential(id, secret, nil)
	bearer, token, err := mintScopeProjectToken(ctx, endpoint, credential)
	if err != nil {
		return nil, err
	}
	org := environment["REAL_API_ORGANIZATION_ID"]
	if org == "" {
		org, err = scopeProjectOrganization(ctx, bearer, environment["K0RDENT_PROJECT"])
		if err != nil {
			return nil, err
		}
	}
	region := environment["K0RDENT_REGION"]
	if !scopeProjectID.MatchString(org) || !tfName.MatchString(region) {
		return nil, errors.New("temporary project needs a valid organization ID and region")
	}
	if permissionErr := checkScopeProjectPermissions(ctx, endpoint, token, org); permissionErr != nil {
		return nil, permissionErr
	}
	api, err := k0rdent.New(endpoint, k0rdent.WithCredential(credential))
	if err != nil {
		return nil, err
	}
	return &ScopeProject{api: api, org: org, region: region, environment: environment}, nil
}

func mintScopeProjectToken(ctx context.Context, endpoint string, credential k0rdent.Credential) (*k0rdent.ClientWithResponses, string, error) {
	plain, err := k0rdent.New(endpoint)
	if err != nil {
		return nil, "", err
	}
	body, err := credential.Grant()
	if err != nil {
		return nil, "", err
	}
	result, err := plain.MintTokenWithResponse(ctx, body)
	if err != nil {
		return nil, "", err
	}
	if result.JSON200 == nil || result.JSON200.CheckAccessToken() != nil {
		return nil, "", fmt.Errorf("credential token request returned HTTP %d or an invalid access token", result.StatusCode())
	}
	token := result.JSON200.AccessToken
	bearer, err := k0rdent.New(endpoint, k0rdent.WithBearerToken(token))
	if err != nil {
		return nil, "", err
	}
	return bearer, token, nil
}

func scopeProjectOrganization(ctx context.Context, api *k0rdent.ClientWithResponses, project string) (string, error) {
	rows, err := (inventoryList{"/v1/regions/global/projects", "projects", true, func(ctx context.Context, q inventoryQuery) (*http.Response, error) {
		return api.ListProjects(ctx, &k0rdent.ListProjectsParams{Search: &project, Offset: q.offset, Limit: q.limit})
	}}).rows(ctx)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.ID == project && row.OrganizationID != "" {
			return row.OrganizationID, nil
		}
	}
	return "", errors.New("could not resolve the organization of K0RDENT_PROJECT (set REAL_API_ORGANIZATION_ID)")
}

// Run creates the project with the checkout's provider and keeps a private
// recovery directory under the release proof directory.
func (p *ScopeProject) Run(ctx context.Context, proofDir, binary string, out io.Writer, use func(string) error) error {
	cli, err := execpath.PinTerraformCLI(binary)
	if err != nil {
		return err
	}
	var entropy [8]byte
	rand.Read(entropy[:])
	runID := "acc-" + hex.EncodeToString(entropy[:])
	id := runID + "-token-scope"
	dir := filepath.Join(proofDir, runID)
	if mkdirErr := os.Mkdir(dir, 0o700); mkdirErr != nil {
		return mkdirErr
	}
	o := newOutput(out, out)
	rc, err := buildProvider(ctx, o, ".", dir, "0.0.0-real-api")
	if err != nil {
		return err
	}
	if configErr := writeScopeProjectConfig(dir, p.org, p.region, id); configErr != nil {
		return configErr
	}
	e := maps.Clone(p.environment)
	e["TF_CLI_CONFIG_FILE"] = rc
	e["TF_DATA_DIR"] = filepath.Join(dir, ".terraform")
	lock, err := LockHardwareChildren(proofDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	runner := tfRun{o: o, bin: cli, dir: dir, env: scopeTerraformEnv(e), results: filepath.Join(dir, "summary"), ownGroup: true,
		sweepEndpoint: e[envVar("ENDPOINT")], hardwareLock: lock}
	fmt.Fprintf(out, "Run %s: temporary project %s/%s in %s. Terraform state, logs and cleanup instructions: %s\n", runID, p.org, id, p.region, dir)
	note := fmt.Sprintf("Temporary project %s/%s in %s. Use the same endpoint and organization credential as preflight.\n"+
		"For kind, export the saved REAL_API_ORG_CLIENT_ID and REAL_API_ORG_CLIENT_SECRET as K0RDENT_CLIENT_ID and K0RDENT_CLIENT_SECRET.\n"+
		"Set TF_CLI_CONFIG_FILE to terraform.rc in this directory (absolute path) and run %q destroy from this directory.\n"+
		"If state is missing after an interrupted apply, confirm the UID in this run's create record and the project description %q before running %q import %s %s/%s, then destroy.\n",
		p.org, id, p.region, cli.Path(), id, cli.Path(), scopeProjectAddress, p.org, id)
	if writeErr := os.WriteFile(runner.results, []byte(note), 0o600); writeErr != nil {
		return writeErr
	}
	return p.runScopeProject(ctx, &runner, id, use)
}

func writeScopeProjectConfig(dir, org, region, id string) error {
	//lintignore:AT004 // The standalone release run configures its own provider with project deletion protection.
	config := fmt.Sprintf(`terraform {
  required_providers {
    k0rdent = {
      source = %q
    }
  }
}

provider "k0rdent" {
  delete_nonempty_projects = false
}

resource "k0rdent_project" "scope" {
  id              = %q
  display_name    = %q
  description     = %q
  organization_id = %q
  region          = %q
}
`, provider.RegistryNamespace+"/"+provider.ProviderTypeName, id, id, id, org, region)
	return os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o600)
}

func scopeTerraformEnv(e map[string]string) []string {
	var vars []string
	for _, key := range slices.Sorted(maps.Keys(e)) {
		if key != "TF_REATTACH_PROVIDERS" && key != "TF_CLI_ARGS" && !strings.HasPrefix(key, "TF_CLI_ARGS_") {
			vars = append(vars, key+"="+e[key])
		}
	}
	return vars
}

func (p *ScopeProject) runScopeProject(ctx context.Context, runner *tfRun, id string, use func(string) error) (err error) {
	observed, err := p.getProject(ctx, id)
	if err != nil {
		return err
	}
	if observed != nil {
		return fmt.Errorf("temporary project %s already exists", id)
	}
	list := sweepListFromEnv(func(key string) string { return p.environment[key] })
	if err = RecordHardwareName(list, "project", id); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if cleanupErr := p.destroyScopeProject(cleanup, runner, id); cleanupErr != nil {
			cleanupErr = fmt.Errorf("%w. Recovery instructions: %s", cleanupErr, runner.results)
			runner.result("FAIL", "cleanup", cleanupErr.Error())
			err = errors.Join(err, cleanupErr)
		}
	}()
	if err := runner.step(ctx, "apply", runner.dir, tfAction{operation: tfApply}); err != nil {
		return err
	}
	return use(id)
}

func (p *ScopeProject) destroyScopeProject(ctx context.Context, runner *tfRun, id string) error {
	state, err := scopeProjectState(runner)
	if err != nil {
		return err
	}
	addresses := strings.Fields(string(state))
	switch {
	case len(addresses) == 1 && addresses[0] == scopeProjectAddress:
	case len(addresses) == 0:
		imported, importErr := p.importScopeProject(ctx, runner, id)
		if importErr != nil || !imported {
			return importErr
		}
	default:
		return fmt.Errorf("unexpected Terraform state addresses: %s", strings.Join(addresses, ", "))
	}
	if destroyErr := runner.step(ctx, "destroy", runner.dir, tfAction{operation: tfDestroy}); destroyErr != nil {
		return destroyErr
	}
	remaining, err := p.readScopeProjectWithRetry(ctx, id)
	if err == nil && remaining != nil {
		return fmt.Errorf("temporary project %s remains after Terraform destroy", id)
	}
	if err == nil {
		runner.result("PASS", "inventory", "the project is absent")
	}
	return err
}

func (p *ScopeProject) importScopeProject(ctx context.Context, runner *tfRun, id string) (bool, error) {
	project, err := p.readScopeProjectWithRetry(ctx, id)
	if err != nil || project == nil {
		return false, err
	}
	if project.Description == nil || *project.Description != id {
		return false, fmt.Errorf("refusing to clean up project %s without its run description", id)
	}
	list := sweepListFromEnv(func(key string) string { return p.environment[key] })
	records, err := ReadHardwareSweep(list.Path, list.Run, list.Endpoint)
	if err != nil {
		return false, fmt.Errorf("refusing to clean up project %s without its create record: %w", id, err)
	}
	if project.Uid == nil || !records.Made[SweepObject{Kind: "project", Parent: p.org, ID: id, UID: project.Uid.String()}] {
		return false, fmt.Errorf("refusing to clean up project %s without a matching UID from this run's create", id)
	}
	action := tfAction{operation: tfImport, addresses: []string{scopeProjectAddress}, id: p.org + "/" + id}
	return true, runner.step(ctx, "import", runner.dir, action)
}

func (p *ScopeProject) readScopeProjectWithRetry(ctx context.Context, id string) (*k0rdent.Project, error) {
	return behavior.Wait(ctx, id, behavior.WaitOptions{Interval: time.Second, Success: []string{"read"}},
		func(ctx context.Context) (*k0rdent.Project, string, error) {
			project, err := p.getProject(ctx, id)
			return project, "read", err
		})
}

func scopeProjectState(runner *tfRun) ([]byte, error) {
	if _, err := os.Stat(filepath.Join(runner.dir, terraformStateFile)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return runner.output(runner.dir, tfAction{operation: tfStateLS})
}

func (p *ScopeProject) getProject(ctx context.Context, id string) (*k0rdent.Project, error) {
	result, err := p.api.GetProjectInOrgWithResponse(ctx, p.org, id)
	if err != nil {
		return nil, err
	}
	if result.StatusCode() == http.StatusNotFound || result.JSON200 != nil {
		return result.JSON200, nil
	}
	return nil, fmt.Errorf("read temporary project %s: %w", id, k0rdent.NewAPIError(result.HTTPResponse, result.Body))
}
