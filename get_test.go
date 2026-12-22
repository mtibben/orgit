package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGetArgs(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", workspace)
	for _, tt := range []struct {
		input, path, ref string
	}{
		{"github.com/user/project@commit", "github.com/user/project", "commit"},
		{"github.com/user/project@latest", "github.com/user/project", "latest"},
		{"gitlab.com/group/team/project@latest", "gitlab.com/group/team/project", "latest"},
		{"https://example.org/team/repo.git@latest", "example.org/team/repo", "latest"},
		{"github.com/user/project@refs/tags/latest", "github.com/user/project", "refs/tags/latest"},
		{"github.com/user/project", "github.com/user/project", ""},
		{"github.com/org/group/project", "github.com/org/group/project", ""},
		{"github.com/org/group/project/", "github.com/org/group/project", ""},
		{"gitlab.com/org/group/project/@topic/branch", "gitlab.com/org/group/project", "topic/branch"},
		{"https://example.org/team/repo.git", "example.org/team/repo", ""},
	} {
		t.Run(tt.input, func(t *testing.T) {
			repo, ref, err := parseGetArg(newRepoProviders(), tt.input, false)
			if err != nil {
				t.Fatal(err)
			}
			if want := "https://" + tt.path + ".git"; repo.String() != want {
				t.Errorf("clone URL = %q, want %q", repo, want)
			}
			if ref != tt.ref {
				t.Errorf("ref = %q, want %q", ref, tt.ref)
			}
			if got, want := getLocalDir(repo), filepath.Join(workspace, tt.path); got != want {
				t.Errorf("local directory = %q, want %q", got, want)
			}
		})
	}
}

func TestGitErrorOutputKeepsLastDiagnostics(t *testing.T) {
	var output gitErrorOutput
	for _, message := range []string{strings.Repeat("x", 5000), "fatal: clone failed\n"} {
		if n, err := output.Write([]byte(message)); err != nil || n != len(message) {
			t.Fatalf("wrote %d of %d bytes, err = %v", n, len(message), err)
		}
	}
	if len(output) != 4096 || !strings.HasSuffix(string(output), "fatal: clone failed\n") {
		t.Errorf("expected the last 4096 bytes including the failure")
	}
}
