package repocheck

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

const goSonarProfile = "Sonar way comprehensive"
const sonarScannerImage = "sonarsource/sonar-scanner-cli:12.4.0.4321_8.4.0@sha256:6e6eca4d552695a98fb7dab84f0c1bd0885ebbfe272654d1552e24bd7f452d51"

var sonarGeneratedGo = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.$`)

func TestSonarCI(t *testing.T) {
	if os.Getenv("SONAR_CI_RUN") != "1" {
		t.Skip("requires the private SonarQube service")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	root := repoRoot(t)
	scanner := newSonarCI(ctx, t)
	project := "provider-quality-" + sonarNonce(t)
	sources := sonarSourceFiles(ctx, t, root)
	task := scanner.scan(ctx, t, root, project)
	scanner.wait(ctx, t, "/api/ce/task", url.Values{"id": {task}}, "SUCCESS")
	scanner.checkCoverage(ctx, t, project, sources)
	issues, err := scanner.issues(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	hotspots, err := scanner.hotspots(ctx, project)
	if err != nil {
		t.Fatalf("can't check SonarQube security hotspots: %v", err)
	}
	checkSonarIssues(t, root, append(issues, hotspots...))
	if destination := os.Getenv("SONAR_RESULT_OUT"); destination != "" {
		receipt, err := json.Marshal(struct {
			Status  string         `json:"ce_status"`
			Scanner string         `json:"scanner_image"`
			Issues  []sonarFinding `json:"issues"`
		}{"SUCCESS", sonarScannerImage, append([]sonarFinding{}, issues...)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, append(receipt, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type sonarCI struct {
	api, network, password string
	client                 *http.Client
}

func newSonarCI(ctx context.Context, t *testing.T) sonarCI {
	t.Helper()
	port, err := strconv.ParseUint(os.Getenv("SONAR_CI_PORT"), 10, 16)
	net := os.Getenv("SONAR_CI_NETWORK")
	if err != nil || port == 0 || net == "" {
		t.Fatal("SONAR_CI_PORT and SONAR_CI_NETWORK must identify the private service")
	}
	s := sonarCI{
		api: "http://127.0.0.1:" + strconv.FormatUint(port, 10), network: net,
		client: &http.Client{
			Transport:     &http.Transport{},
			Timeout:       8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	t.Cleanup(s.client.CloseIdleConnections)
	s.wait(ctx, t, "/api/system/status", nil, "UP")
	s.setPassword(ctx, t, os.Getenv("SONAR_CI_ADMIN_FILE"))
	s.post(ctx, t, "/api/qualityprofiles/set_default", url.Values{"language": {"go"}, "qualityProfile": {goSonarProfile}}, nil)
	var profiles struct {
		Profiles []struct {
			Name  string `json:"name"`
			Rules int    `json:"activeRuleCount"`
		} `json:"profiles"`
	}
	s.get(ctx, t, "/api/qualityprofiles/search", url.Values{"language": {"go"}, "defaults": {"true"}}, &profiles)
	if len(profiles.Profiles) != 1 || profiles.Profiles[0].Name != goSonarProfile || profiles.Profiles[0].Rules != 23 {
		t.Fatalf("unexpected Go default profile: %+v", profiles.Profiles)
	}
	return s
}

func (s *sonarCI) setPassword(ctx context.Context, t *testing.T, localFile string) {
	t.Helper()
	if localFile != "" {
		saved, err := os.ReadFile(localFile)
		if err == nil {
			s.password = strings.TrimSpace(string(saved))
			if s.password == "" {
				t.Fatal("the private server admin password file is empty")
			}
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	s.password = "admin"
	next := sonarNonce(t) + "aA1!"
	s.post(ctx, t, "/api/users/change_password", url.Values{
		"login": {"admin"}, "previousPassword": {s.password}, "password": {next},
	}, nil)
	s.password = next
	if localFile != "" {
		if err := os.WriteFile(localFile, []byte(next), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func sonarNonce(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func (s sonarCI) request(ctx context.Context, method, path string, form url.Values, result any) error {
	location := s.api + path
	var body *strings.Reader
	if method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	} else {
		location += "?" + form.Encode()
		body = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(ctx, method, location, body)
	if err != nil {
		return err
	}
	if s.password != "" {
		req.SetBasicAuth("admin", s.password)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("SonarQube %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("SonarQube %s: HTTP %d", path, resp.StatusCode)
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

func (s sonarCI) get(ctx context.Context, t *testing.T, path string, query url.Values, result any) {
	t.Helper()
	if err := s.request(ctx, http.MethodGet, path, query, result); err != nil {
		t.Fatal(err)
	}
}

func (s sonarCI) post(ctx context.Context, t *testing.T, path string, form url.Values, result any) {
	t.Helper()
	if err := s.request(ctx, http.MethodPost, path, form, result); err != nil {
		t.Fatal(err)
	}
}

func (s sonarCI) wait(ctx context.Context, t *testing.T, path string, query url.Values, want string) {
	t.Helper()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var state struct {
			Status string `json:"status"`
			Task   struct {
				Status string `json:"status"`
			} `json:"task"`
		}
		err := s.request(ctx, http.MethodGet, path, query, &state)
		status := state.Status
		if status == "" {
			status = state.Task.Status
		}
		if err == nil {
			switch status {
			case want:
				return
			case "FAILED", "CANCELED":
				t.Fatalf("SonarQube %s: %s", path, status)
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for SonarQube %s to reach %s: last status %q, %v", path, want, status, err)
		case <-ticker.C:
		}
	}
}

var sonarGeneratedPaths = []string{
	"internal/k0rdent/client.gen.go",
	"internal/k0rdent/contract.gen.go",
	"internal/k0rdent/limits.gen.go",
	"internal/k0rdent/sdk/operations.gen.go",
	"internal/k0rdent/types.gen.go",
}

func sonarSourceFiles(ctx context.Context, t *testing.T, root string) []string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "-z", "--", "*.go", ":(exclude,glob)**/vendor/**", ":(exclude,glob)**/*_test.go")
	cmd.Dir = root
	cmd.Env = testutil.GitEnv()
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var source, generated []string
	for name := range strings.SplitSeq(strings.TrimSuffix(string(data), "\x00"), "\x00") {
		contents, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if sonarGeneratedGo.Match(contents) {
			generated = append(generated, name)
		} else {
			source = append(source, name)
		}
	}
	if !slices.Equal(generated, sonarGeneratedPaths) {
		t.Fatalf("Sonar generated Go paths = %v, want reviewed paths %v", generated, sonarGeneratedPaths)
	}
	return source
}

func (s sonarCI) checkCoverage(ctx context.Context, t *testing.T, project string, want []string) {
	t.Helper()
	query := url.Values{"component": {project}, "strategy": {"leaves"}, "qualifiers": {"FIL"}, "ps": {"500"}}
	got, err := collectSonarPages(func(page int) (sonarPaging, []sonarSource, error) {
		query.Set("p", strconv.Itoa(page))
		var data struct {
			Paging     sonarPaging
			Components []sonarSource
		}
		err := s.request(ctx, http.MethodGet, "/api/components/tree", query, &data)
		return data.Paging, data.Components, err
	}, func(file sonarSource) string { return file.Path })
	if err != nil {
		t.Fatal(err)
	}
	files := make([]string, 0, len(got))
	for _, file := range got {
		files = append(files, file.Path)
	}
	slices.Sort(files)
	if !slices.Equal(files, want) {
		t.Fatalf("Sonar source coverage differs from tracked Go files: got %d, want %d; first differing path: %v",
			len(files), len(want), firstSonarPathDifference(files, want))
	}
}

type sonarSource struct{ Path string }

func firstSonarPathDifference(got, want []string) string {
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			return fmt.Sprintf("got %q, want %q", got[i], want[i])
		}
	}
	return "file counts differ"
}

func (s sonarCI) scan(ctx context.Context, t *testing.T, root, project string) string {
	t.Helper()
	dir := t.TempDir()
	properties := []string{
		"sonar.projectKey=" + project,
		"sonar.projectBaseDir=/usr/src",
		"sonar.sources=.",
		"sonar.tests=.",
		"sonar.inclusions=**/*.go",
		"sonar.exclusions=" + "**/*_test.go,**/vendor/**," + strings.Join(sonarGeneratedPaths, ","),
		"sonar.test.inclusions=**/*_test.go",
		"sonar.test.exclusions=**/vendor/**",
		"sonar.scm.disabled=true",
		"sonar.sourceEncoding=UTF-8",
		"sonar.qualitygate.wait=false",
	}
	if err := os.WriteFile(filepath.Join(dir, "sonar.properties"), []byte(strings.Join(properties, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var token struct {
		Value string `json:"token"`
	}
	s.post(ctx, t, "/api/user_tokens/generate", url.Values{"name": {project}}, &token)
	if token.Value == "" {
		t.Fatal("SonarQube did not return a scan token")
	}
	scannerURL := os.Getenv("SONAR_CI_SCANNER_URL")
	if scannerURL == "" {
		scannerURL = "http://sonarqube:9000"
	}
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", s.network,
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-e", "SONAR_TOKEN", "-e", "SONAR_HOST_URL="+scannerURL,
		"-e", "SCANNER_WORKDIR_PATH=/work/scannerwork", "-e", "SONAR_USER_HOME=/work", "-e", "SONAR_SCANNER_JAVA_OPTS=-Xmx2g",
		"-v", root+":/usr/src:ro", "-v", dir+":/work",
		sonarScannerImage, "-Dproject.settings=/work/sonar.properties")
	cmd.Env = append(os.Environ(), "SONAR_TOKEN="+token.Value)
	log, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("SonarQube scanner: %v\n%s", err, strings.ReplaceAll(string(log), token.Value, "[redacted]"))
	}
	report, err := os.ReadFile(filepath.Join(dir, "scannerwork", "report-task.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(report), "\n") {
		if id, ok := strings.CutPrefix(line, "ceTaskId="); ok && id != "" {
			return id
		}
	}
	t.Fatal("SonarQube scan did not report a compute task ID")
	return ""
}
