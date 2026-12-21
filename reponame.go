package main

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

type FilePath string

// RepoName is the full name of a repository in the format "provider.tld/path"
type RepoName struct {
	Host string
	Path string
}

func (r RepoName) String() string {
	return path.Join(r.Host, r.Path)
}

func (r RepoName) LocalPathAbsolute() string {
	return filepath.Join(getWorkspaceDir(), r.Host, r.Path)
}

func (r RepoName) GitUrl() string {
	return fmt.Sprintf("https://%s.git", r.String())
}

var workspacePathRe = regexp.MustCompile(`^(?:https?://)?([^/]+\.[^/]+)/(.+)$`)

// parseNamespace preserves the entire group path, including a literal .git suffix.
func parseNamespace(rawName string) (RepoName, error) {
	parts := workspacePathRe.FindStringSubmatch(rawName)
	if parts == nil {
		return RepoName{}, fmt.Errorf("invalid repository name: %s", rawName)
	}
	return RepoName{Host: parts[1], Path: strings.Trim(path.Clean(parts[2]), "/")}, nil
}

// ParseRepoName accepts a workspace path, web URL, or HTTPS clone URL.
func ParseRepoName(rawName string) (RepoName, error) {
	if strings.HasPrefix(rawName, "https://") || strings.HasPrefix(rawName, "http://") {
		rawName = strings.TrimSuffix(strings.TrimRight(rawName, "/"), ".git")
	}
	return parseNamespace(rawName)
}

func MustParseRepoName(rawName string) RepoName {
	r, err := ParseRepoName(rawName)
	if err != nil {
		panic(err)
	}
	return r
}
