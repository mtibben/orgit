package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A self-referencing symlink reliably fails Stat, even as root.
func makeLoop(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(name), name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestGetStatErrors(t *testing.T) {
	for _, path := range []string{".", ".git", ".git/index.lock", ".gitmodules"} {
		t.Run(path, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "project")
			name := filepath.Join(dir, path)
			makeLoop(t, name)
			c := getCmdContext{workingDir: dir}
			var err error
			switch path {
			case ".git/index.lock":
				err = c.checkUpdateLock()
			case ".gitmodules":
				err = c.updateReleaseSubmodules()
			default:
				err = c.doGet(nil, "", false)
			}
			var statErr *os.PathError
			if !errors.As(err, &statErr) || statErr.Path != name {
				t.Fatalf("expected stat error for %q, got %v", name, err)
			}
		})
	}
}

func TestSyncStatErrors(t *testing.T) {
	for _, name := range []string{"checkout", "archive source", "archive destination"} {
		t.Run(name, func(t *testing.T) {
			w := gitWorkspace(t)
			repo := testRemoteRepo("project")
			repo.isArchived = name != "checkout"
			dir := repo.name.localPathAbsolute()
			if name == "archive destination" {
				writeFile(t, filepath.Join(dir, "notes"), "keep")
				dir = filepath.Join(w, archiveDir, repo.name.String())
			}
			makeLoop(t, dir)
			useWorkspaceProvider(t, repo)
			logger := newProgressLogger("quiet")
			err := doSync(context.Background(), "git.example.org/team", true, true, true, false, logger)
			var statErr *os.PathError
			if !errors.As(err, &statErr) || statErr.Path != dir {
				t.Fatalf("expected stat error for %q, got %v", dir, err)
			}
			if logger.stats != (syncStats{total: 1, failed: 1}) {
				t.Fatalf("expected one failed operation, got %+v", logger.stats)
			}
			if name == "archive destination" {
				checkFile(t, filepath.Join(repo.name.localPathAbsolute(), "notes"), "keep")
			}
		})
	}
}
