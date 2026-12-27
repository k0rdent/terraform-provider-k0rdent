package main

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const githubRepositoryURL = "https://github.com/k0rdent/terraform-provider-k0rdent/"

type registryLinks struct {
	repo fs.FS
	docs fs.FS
}

func newRegistryLinks(dir string) registryLinks {
	return registryLinks{repo: os.DirFS(filepath.Dir(filepath.Clean(dir))), docs: os.DirFS(dir)}
}

func (l registryLinks) location(target string) (fs.FS, string) {
	if page, ok := strings.CutPrefix(target, "docs/"); ok {
		return l.docs, page
	}
	return l.repo, target
}

func registryPage(file string) bool {
	if file == "index.md" {
		return true
	}
	kind, name, ok := strings.Cut(file, "/")
	if !ok || strings.Contains(name, "/") || path.Ext(name) != ".md" {
		return false
	}
	switch kind {
	case "guides", "resources", "data-sources", "ephemeral-resources", "list-resources", "actions", "functions":
		return true
	}
	return false
}

func publishRegistryDocs(dir string) error {
	docs, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer docs.Close()
	repo, err := os.OpenRoot(filepath.Dir(filepath.Clean(dir)))
	if err != nil {
		return err
	}
	defer repo.Close()
	links := registryLinks{repo: repo.FS(), docs: docs.FS()}
	if err := writeRegistryGuides(docs, links); err != nil {
		return err
	}
	return fs.WalkDir(links.docs, ".", func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !registryPage(file) {
			return nil
		}
		raw, err := fs.ReadFile(links.docs, file)
		if err != nil {
			return err
		}
		page := "docs/" + file
		out, err := links.rewrite(page, page, string(raw))
		if err != nil || out == string(raw) {
			return err
		}
		return docs.WriteFile(filepath.FromSlash(file), []byte(out), 0o600)
	})
}

// Match inline Markdown links and consume code spans before looking inside them.
// The generated docs use inline links, with backticks allowed in link labels.
var markdownLink = regexp.MustCompile("`+[^`]+`+" + `|!?\[[^\[\]]*\]\(<?([^\s)>]+)>?`)
var markdownFence = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")

func (l registryLinks) rewrite(source, page, body string) (string, error) {
	var out strings.Builder
	var fence string
	start, offset := 0, 0
	for line := range strings.SplitAfterSeq(body, "\n") {
		lineStart := offset
		offset += len(line)
		marker := markdownFence.FindStringSubmatch(line)
		if marker == nil {
			continue
		}
		switch {
		case fence == "":
			if err := l.rewriteText(&out, source, page, body[start:lineStart]); err != nil {
				return "", err
			}
			fence, start = marker[1], lineStart
		case strings.HasPrefix(marker[1], fence) && strings.TrimSpace(strings.TrimLeft(line, " ")[len(marker[1]):]) == "":
			out.WriteString(body[start:offset])
			fence, start = "", offset
		}
	}
	if fence != "" {
		out.WriteString(body[start:])
	} else if err := l.rewriteText(&out, source, page, body[start:]); err != nil {
		return "", err
	}
	return out.String(), nil
}

func (l registryLinks) rewriteText(out *strings.Builder, source, page, prose string) error {
	end := 0
	for _, match := range markdownLink.FindAllStringSubmatchIndex(prose, -1) {
		start, stop := match[2], match[3]
		if start < 0 {
			continue
		}
		dest := prose[start:stop]
		href, err := l.destination(source, page, dest)
		if err != nil {
			return fmt.Errorf("%s links to %q: %w", source, dest, err)
		}
		out.WriteString(prose[end:start])
		out.WriteString(href)
		end = stop
	}
	out.WriteString(prose[end:])
	return nil
}

func (l registryLinks) destination(source, page, dest string) (string, error) {
	href, err := url.Parse(dest)
	if err != nil {
		return "", err
	}
	if href.IsAbs() || href.Host != "" || href.Path == "" {
		return dest, nil
	}
	target := path.Join(path.Dir(source), href.Path)
	if !fs.ValidPath(target) || strings.HasPrefix(href.Path, "/") {
		return "", fmt.Errorf("link must resolve inside the repository")
	}
	return l.pageURL(page, target, linkSuffix(href))
}

func (l registryLinks) pageURL(page, target, suffix string) (string, error) {
	for _, g := range registryGuides {
		guidePage := "docs/" + g.page()
		if target == g.source || target == guidePage {
			sourceFS, file := l.location(g.source)
			if _, err := fs.Stat(sourceFS, file); err != nil {
				return "", err
			}
			return relativeRegistryLink(page, guidePage, suffix)
		}
	}
	targetFS, name := l.location(target)
	info, err := fs.Stat(targetFS, name)
	if err != nil {
		return "", err
	}
	if file, ok := strings.CutPrefix(target, "docs/"); ok && registryPage(file) {
		return relativeRegistryLink(page, target, suffix)
	}
	view := "blob"
	if info.IsDir() {
		view = "tree"
	}
	return githubRepositoryURL + view + "/main/" + (&url.URL{Path: target}).EscapedPath() + suffix, nil
}

func relativeRegistryLink(page, target, suffix string) (string, error) {
	rel, err := filepath.Rel(filepath.FromSlash(path.Dir(page)), filepath.FromSlash(target))
	if err != nil {
		return "", err
	}
	// Both registries route relative Markdown links within the selected version.
	return (&url.URL{Path: filepath.ToSlash(rel)}).EscapedPath() + suffix, nil
}

func linkSuffix(href *url.URL) string {
	return (&url.URL{RawQuery: href.RawQuery, ForceQuery: href.ForceQuery, Fragment: href.Fragment, RawFragment: href.RawFragment}).String()
}
