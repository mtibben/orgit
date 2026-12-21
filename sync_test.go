package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIgnoreDirectoryRules(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	writeFile(t, filepath.Join(w, ".orgitignore"), "build/\r\nkeep\n!keep/\ncache/\n!cache\n")
	patterns, err := getIgnorePatterns(w)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		file, dir bool
	}{
		{"team/build", false, true},
		{"team/build/output", true, true},
		{"team/keep", true, false},
		{"team/cache", false, false},
	} {
		if got := patterns.files.MatchesPath(tc.name); got != tc.file {
			t.Errorf("file %s ignored = %v, want %v", tc.name, got, tc.file)
		}
		if got := patterns.dirs.MatchesPath(tc.name); got != tc.dir {
			t.Errorf("directory %s ignored = %v, want %v", tc.name, got, tc.dir)
		}
	}
}

func TestProtectedRepositoryPaths(t *testing.T) {
	paths := tidyPaths{roots: make(map[string]bool), parents: make(map[string]bool)}
	paths.protect("gitlab.com/example/path1/path2")

	tests := []struct {
		filename string
		expected bool
	}{
		{"gitlab.com/example/path1/path2/path3", true},
		{"gitlab.com/example/path1/path2other", false},
		{"gitlab.com/example/path1/path2.git", false},
		{"gitlab.com/example/path1/path2", true},
		{"gitlab.com/example/path1.git", false},
		{"gitlab.com/example/path1", false},
		{"github.com/example", false},
		{"github.com", false},
	}

	for _, test := range tests {
		result := paths.contains(test.filename)
		if result != test.expected {
			t.Errorf("contains(%s) returned %v, expected %v", test.filename, result, test.expected)
		}
	}
}

func TestSyncUnknownHost(t *testing.T) {
	done := make(chan error, 1)
	go func() {
		done <- doSync(context.Background(), newRepoProviders(), "unknown.invalid/group", false, false, false, false, newProgressLogger("info"))
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "GITLAB_HOSTS") {
			t.Fatalf("expected a GitLab configuration hint, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sync hung on an unknown host")
	}
}
