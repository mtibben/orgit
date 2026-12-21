package main

import (
	"testing"
)

func TestParseRepoName(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		expected    repoName
		expectError bool
	}{
		{
			name:        "Valid URL with https and .git",
			input:       "https://example.com/path/to/repo.git",
			expected:    repoName{host: "example.com", path: "path/to/repo"},
			expectError: false,
		},
		{
			name:        "Valid URL with https without .git",
			input:       "https://example.com/path/to/repo",
			expected:    repoName{host: "example.com", path: "path/to/repo"},
			expectError: false,
		},
		{
			name:        "Valid URL without https and .git",
			input:       "example.com/path/to/repo",
			expected:    repoName{host: "example.com", path: "path/to/repo"},
			expectError: false,
		},
		{
			name:        "Valid URL with trailing slash",
			input:       "example.com/path/to/repo/",
			expected:    repoName{host: "example.com", path: "path/to/repo"},
			expectError: false,
		},
		{
			name:        "Valid URL without https and with .git",
			input:       "example.com/path/to/repo.git",
			expected:    repoName{host: "example.com", path: "path/to/repo.git"},
			expectError: false,
		},
		{
			name:        "Valid URL with extra slashes",
			input:       "example.com//path//to///repo",
			expected:    repoName{host: "example.com", path: "path/to/repo"},
			expectError: false,
		},
		{
			name:        "Invalid URL",
			input:       "not a url",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseRepoName(tt.input)
			if tt.expectError {
				if err == nil {
					t.Errorf("Expected an error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("Did not expect an error but got one: %v", err)
				}
				if result.host != tt.expected.host || result.path != tt.expected.path {
					t.Errorf("Expected %v, got host %v path %v", tt.expected, result.host, result.path)
				}
			}
		})
	}
}

func TestDottedGitlabPaths(t *testing.T) {
	for _, group := range []string{"acme/gitops.gitlab/team", "acme/tools.git"} {
		for _, prefix := range []string{"https://", ""} {
			name, err := parseNamespace(prefix + "gitlab.com/" + group)
			if err != nil || name.String() != "gitlab.com/"+group {
				t.Errorf("namespace %q: got %q, %v", group, name, err)
			}
		}
	}
	for _, suffix := range []string{"", ".git", ".git/"} {
		const project = "gitlab.com/acme/gitops.gitlab/team/repo"
		name, err := parseRepoName("https://" + project + suffix)
		if err != nil || name.String() != project {
			t.Errorf("repository with suffix %q: got %q, %v", suffix, name, err)
		}
	}
}

func mustParseRepoName(rawName string) repoName {
	r, err := parseRepoName(rawName)
	if err != nil {
		panic(err)
	}
	return r
}
