package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
)

type cargoSettings struct {
	compiler, sdkRoot string
	replacesSources   bool
}

// Check both names even when config shadows config.toml. Resolve the build
// directory first because Cargo walks its real ancestors.
func (h inputHash) cargoConfigs(buildDir, cargoHome string, settings *cargoSettings) error {
	buildDir, err := filepath.EvalSymlinks(buildDir)
	if err != nil {
		return err
	}
	var dirs []string
	for dir := buildDir; ; dir = filepath.Dir(dir) {
		dirs = append(dirs, filepath.Join(dir, cargoConfigDir))
		if filepath.Dir(dir) == dir {
			break
		}
	}
	// Apply settings from low to high priority. In one directory the
	// legacy filename takes precedence over the whole config.toml.
	for _, dir := range slices.Backward(append(dirs, cargoHome)) {
		var active map[string]any
		for _, name := range []string{"config.toml", "config"} {
			config, err := h.cargoConfig(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			if config != nil {
				active = config
			}
		}
		settings.apply(filepath.Dir(dir), active)
	}
	return nil
}

func (s *cargoSettings) apply(base string, config map[string]any) {
	s.replacesSources = s.replacesSources || replacesCargoSources(config)
	if name, ok := configValue(config, toml.Key{"build", "rustc"}).(string); ok {
		s.compiler = configPath(base, name)
	}
	value := configValue(config, toml.Key{"env", "SDKROOT"})
	if table, ok := value.(map[string]any); ok {
		value = table["value"]
		if name, ok := value.(string); ok && table["relative"] == true && !filepath.IsAbs(name) {
			value = filepath.Join(base, name)
		}
	}
	if sdk, ok := value.(string); ok {
		s.sdkRoot = sdk
	}
}

// A replacement can leave registry IDs in Cargo.lock even when Cargo
// builds from a directory outside registry/src.
func replacesCargoSources(config map[string]any) bool {
	sources, ok := config["source"].(map[string]any)
	if !ok {
		return false
	}
	for name := range sources {
		for _, key := range []string{"replace-with", "directory", "local-registry", "git"} {
			if configValue(config, toml.Key{"source", name, key}) != nil {
				return true
			}
		}
	}
	return false
}

func (h inputHash) cargoConfig(path string) (map[string]any, error) {
	data, err := readConfigFile(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config map[string]any
	meta, err := toml.Decode(string(data), &config)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse Cargo configuration %s: %w", path, err)
	}
	if _, ok := config["include"]; ok {
		return nil, fmt.Errorf("the zizmor build can't use the top-level include in %s. Remove the include or set %s to a private directory where Cargo won't read this file", path, zizmorCacheEnv)
	}
	h.add("config", path, string(data))
	// Keys follows file order, including quoted cfg expressions and triples.
	for _, key := range meta.Keys() {
		for _, name := range cargoPrograms(key, config) {
			if err := h.configProgram(filepath.Dir(filepath.Dir(path)), name); err != nil {
				return nil, fmt.Errorf("%s in %s: %w", key, path, err)
			}
		}
	}
	return config, nil
}

func configValue(config map[string]any, key toml.Key) any {
	var value any = config
	for _, part := range key {
		table, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = table[part]
	}
	return value
}

// Compiler and linker settings are paths (possibly with spaces). Cargo
// also accepts commands as a space-separated string or an argument array.
func cargoPrograms(key toml.Key, config map[string]any) []string {
	if len(key) < 2 {
		return nil
	}
	if key[0] == "env" {
		return envProgram(key[1], configValue(config, key[:2]))
	}
	value := configValue(config, key)
	if key[0] == "credential-alias" {
		return commandArgs(value, true)
	}
	switch key[0] + "." + key[len(key)-1] {
	case "build.rustc", "build.rustc-wrapper", "build.rustc-workspace-wrapper", "build.rustdoc",
		"target.linker", "target.ar":
		if name, ok := value.(string); ok {
			return []string{name}
		}
	case "target.runner", "doc.browser", "registry.credential-provider", "registries.credential-provider":
		return commandArgs(value, true)
	case "registry.global-credential-providers":
		var names []string
		if providers, ok := value.([]any); ok {
			for _, provider := range providers {
				names = append(names, commandArgs(provider, true)...)
			}
		}
		return names
	case "build.rustflags", "target.rustflags":
		return flagPrograms(value)
	}
	return nil
}

func envProgram(key string, value any) []string {
	if table, ok := value.(map[string]any); ok {
		value = table["value"]
		// Cargo makes even a bare name relative to the configuration
		// root when the table requests it.
		if name, ok := value.(string); ok && table["relative"] == true && !filepath.IsAbs(name) {
			value = "./" + name
		}
	}
	switch key {
	case "RUSTC", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER", "RUSTDOC", "CC", "CXX", "AR", "LD", "RANLIB":
		if name, ok := value.(string); ok {
			return []string{name}
		}
	case "RUSTFLAGS":
		return flagPrograms(value)
	}
	return nil
}

func flagPrograms(value any) []string {
	var names []string
	for _, flag := range commandArgs(value, false) {
		option := strings.TrimPrefix(flag, "-C")
		if path, ok := strings.CutPrefix(option, "linker="); ok {
			names = append(names, path)
		}
	}
	return names
}

func commandArgs(value any, firstOnly bool) []string {
	var args []string
	switch v := value.(type) {
	case string:
		args = strings.Fields(v)
	case []any:
		for _, arg := range v {
			if s, ok := arg.(string); ok {
				args = append(args, s)
			}
		}
	}
	if firstOnly && len(args) > 0 {
		return args[:1]
	}
	return args
}

func configPath(base, name string) string {
	if !filepath.IsAbs(name) && strings.Contains(name, "/") {
		return base + "/" + name
	}
	return name
}

// Cargo resolves paths with slashes two levels up from the config file,
// including for CARGO_HOME/config. An inactive target can name a missing
// program. Record its absence so installing it changes the key too.
func (h inputHash) configProgram(base, name string) error {
	if name == "" {
		return nil
	}
	path := configPath(base, name)
	var err error
	if !filepath.IsAbs(path) {
		path, err = exec.LookPath(path)
	}
	if err == nil {
		err = h.program(path)
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		h.add("missing", base, name)
		return nil
	}
	return err
}
