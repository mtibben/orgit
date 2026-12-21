package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestListWorkspace(t *testing.T) {
	workspace := gitWorkspace(t)
	const clean = "example.org/team/clean"
	const dirty = "example.org/team/dirty"
	const archived = "example.org/team/old"
	for _, path := range []string{clean, dirty, dirty + "/nested", ".archive/" + archived, ".trash/removed"} {
		git(t, workspace, "init", filepath.Join(workspace, path))
	}
	writeFile(t, filepath.Join(workspace, dirty, "notes"), "untracked")
	writeFile(t, filepath.Join(workspace, "unrelated.txt"), "ignored")

	for _, tt := range []struct {
		name  string
		flags []string
		want  []string
	}{
		{"active", []string{}, []string{clean, dirty}},
		{"dirty", []string{"--dirty"}, []string{dirty}},
		{"archived", []string{"--archived"}, []string{archived}},
		{"absolute", []string{"--dirty", "--full-path"}, []string{filepath.Join(workspace, dirty)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newListCommand()
			output := new(strings.Builder)
			cmd.SetOut(output)
			cmd.SetArgs(tt.flags)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSpace(output.String()), "\n")
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("listed %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWorkspaceDefaultsToHome(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", "")
	dir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	got, err := getWorkspaceDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "orgit"); got != want {
		t.Errorf("workspace = %q, want %q", got, want)
	}
}
