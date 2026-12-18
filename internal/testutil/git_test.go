package testutil

import (
	"os"
	"strings"
	"testing"
)

func TestGitEnvRemovesInheritedRepositoryAndConfigSettings(t *testing.T) {
	setInheritedGitEnvironment(t)
	t.Setenv("TESTUTIL_UNRELATED", "kept")

	env := GitEnv()
	values := map[string]string{}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		values[name] = value
		if gitRepositoryEnvironment[name] {
			t.Errorf("GitEnv retained %s", entry)
		}
		if (name == "GIT_CONFIG" || strings.HasPrefix(name, "GIT_CONFIG_")) &&
			entry != "GIT_CONFIG_NOSYSTEM=1" && entry != "GIT_CONFIG_GLOBAL=/dev/null" {
			t.Errorf("GitEnv retained inherited config setting %s", entry)
		}
	}
	if got := values["GIT_CONFIG_NOSYSTEM"]; got != "1" {
		t.Errorf("GIT_CONFIG_NOSYSTEM = %q, want 1", got)
	}
	if got := values["GIT_CONFIG_GLOBAL"]; got != "/dev/null" {
		t.Errorf("GIT_CONFIG_GLOBAL = %q, want /dev/null", got)
	}
	if got := values["TESTUTIL_UNRELATED"]; got != "kept" {
		t.Errorf("unrelated setting = %q, want kept", got)
	}
}

func TestIsolateGitEnvRemovesInheritedRepositoryAndConfigSettings(t *testing.T) {
	setInheritedGitEnvironment(t)

	IsolateGitEnv()

	for name := range gitRepositoryEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			t.Errorf("%s = %q after IsolateGitEnv, want unset", name, value)
		}
	}
	for _, name := range []string{"GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		if value, ok := os.LookupEnv(name); ok {
			t.Errorf("%s = %q after IsolateGitEnv, want unset", name, value)
		}
	}
	if got := os.Getenv("GIT_CONFIG_NOSYSTEM"); got != "1" {
		t.Errorf("GIT_CONFIG_NOSYSTEM = %q, want 1", got)
	}
	if got := os.Getenv("GIT_CONFIG_GLOBAL"); got != "/dev/null" {
		t.Errorf("GIT_CONFIG_GLOBAL = %q, want /dev/null", got)
	}
}

func setInheritedGitEnvironment(t *testing.T) {
	t.Helper()
	for name := range gitRepositoryEnvironment {
		t.Setenv(name, "inherited")
	}
	for _, name := range []string{"GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"} {
		t.Setenv(name, "inherited")
	}
}
