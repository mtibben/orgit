package main

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// repoName is the full name of a repository in the format "provider.tld/path"
type repoName struct {
	host string
	path string
}

func (r repoName) String() string {
	return path.Join(r.host, r.path)
}

func (r repoName) localPathAbsolute() string {
	return filepath.Join(getWorkspaceDir(), r.host, r.path)
}

func (r repoName) gitURL() string {
	return fmt.Sprintf("https://%s.git", r.String())
}

var workspacePathRe = regexp.MustCompile(`^(?:https?://)?([^/]+\.[^/]+)/(.+)$`)

// parseNamespace preserves the entire group path, including a literal .git suffix.
func parseNamespace(rawName string) (repoName, error) {
	parts := workspacePathRe.FindStringSubmatch(rawName)
	if parts == nil {
		return repoName{}, fmt.Errorf("invalid repository name: %s", rawName)
	}
	return repoName{host: parts[1], path: strings.Trim(path.Clean(parts[2]), "/")}, nil
}

// parseRepoName accepts a workspace path, web URL, or HTTPS clone URL.
func parseRepoName(rawName string) (repoName, error) {
	if strings.HasPrefix(rawName, "https://") || strings.HasPrefix(rawName, "http://") {
		rawName = strings.TrimSuffix(strings.TrimRight(rawName, "/"), ".git")
	}
	return parseNamespace(rawName)
}

func mustParseRepoName(rawName string) repoName {
	r, err := parseRepoName(rawName)
	if err != nil {
		panic(err)
	}
	return r
}
