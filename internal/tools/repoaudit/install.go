package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

type auditArchive struct {
	url, filename, sha string
}

func pinnedArchive(tool string) (auditArchive, error) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	var p auditArchive
	switch tool {
	case "gitleaks":
		const version = "8.30.1"
		platforms := map[string][2]string{
			"linux/amd64":  {"linux_x64", "551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb"},
			"linux/arm64":  {"linux_arm64", "e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080"},
			"darwin/amd64": {"darwin_x64", "dfe101a4db2255fc85120ac7f3d25e4342c3c20cf749f2c20a18081af1952709"},
			"darwin/arm64": {"darwin_arm64", "b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5"},
		}
		spec := platforms[platform]
		p.filename, p.sha = "gitleaks_"+version+"_"+spec[0]+".tar.gz", spec[1]
		p.url = "https://github.com/gitleaks/gitleaks/releases/download/v" + version + "/" + p.filename
	case workflowAuditTool:
		const version = "1.33.1"
		platforms := map[string][2]string{
			"linux/amd64":  {"x86_64-unknown-linux-gnu", "3e6a301c7a820a2501915f5a9de8c0486da82bdec7965f068477538a98743d43"},
			"linux/arm64":  {"aarch64-unknown-linux-gnu", "aa487c792a7cbbe86e4f8dccd3b66de33b3b51813c090aaa0842d7ea08a3fc35"},
			"darwin/amd64": {"x86_64-apple-darwin", "8b609d38243c6dd6ddd29bf93d02d886eb507383fe4735b1cde73e66e4de4f29"},
			"darwin/arm64": {"aarch64-apple-darwin", "68516d45723aac36e9c87c47d56e8418009fcb919c6ceb44514d85b9d0c1c011"},
		}
		spec := platforms[platform]
		platformArchive := spec[0] + ".tar.gz"
		p.filename, p.sha = "zizmor-"+version+"-"+platformArchive, spec[1]
		p.url = "https://github.com/zizmorcore/zizmor/releases/download/v" + version + "/zizmor-" + platformArchive
	}
	if p.sha == "" {
		return p, fmt.Errorf("no %s build for %s", tool, platform)
	}
	return p, nil
}

func (a auditSystem) install(tool string) (string, error) {
	pin, err := pinnedArchive(tool)
	if err != nil {
		return "", err
	}
	cache := os.Getenv("TOOLS_BIN")
	if cache == "" {
		cache = filepath.Join(".tools", "bin")
	}
	if !filepath.IsAbs(cache) {
		cache = filepath.Join(a.root, cache)
	}
	path := filepath.Join(cache, pin.filename)
	private := filepath.Join(a.temp, pin.filename)
	archive, err := a.verifiedArchive(pin, path, private)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(private, archive, 0o600); err != nil {
		return "", err
	}
	if code, err := a.command("tar", "-xzf", private, "-C", a.temp, tool); code != 0 || err != nil {
		return "", fmt.Errorf("couldn't unpack %s", tool)
	}
	return filepath.Join(a.temp, tool), nil
}

func (a auditSystem) verifiedArchive(pin auditArchive, path, private string) ([]byte, error) {
	payload, err := os.ReadFile(path)
	if err == nil {
		return payload, pin.verify(path, payload)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	code, err := a.command("curl", "-fsSL", "--retry", "3", "-o", private, pin.url)
	if code != 0 || err != nil {
		return nil, fmt.Errorf("couldn't download %s", pin.filename)
	}
	payload, err = os.ReadFile(private)
	if err != nil {
		return nil, err
	}
	if err := pin.verify(pin.filename, payload); err != nil {
		return nil, err
	}
	return payload, saveArchive(path, payload)
}

func (p auditArchive) verify(name string, payload []byte) error {
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	if digest != p.sha {
		return fmt.Errorf("%s has checksum %s, want %s", name, digest, p.sha)
	}
	return nil
}

func saveArchive(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".audit-download.")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
