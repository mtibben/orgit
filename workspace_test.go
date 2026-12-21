package main

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Fixture paths stay independent of the command's workspace resolution.
func (r repoName) localPathAbsolute() string {
	return filepath.Join(os.Getenv("ORGIT_WORKSPACE"), r.host, r.path)
}

func getLocalDir(repo *url.URL) string {
	return checkoutDir(os.Getenv("ORGIT_WORKSPACE"), repo)
}

func testSyncWorkspace(tb testing.TB) syncWorkspace {
	tb.Helper()
	ws, err := prepareSyncWorkspace(newProgressLogger("quiet"))
	if err != nil {
		tb.Fatal(err)
	}
	return ws
}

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
			provider := newWorkspaceProvider(repo)
			logger := newProgressLogger("quiet")
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, false, logger)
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

func checkWorkspaceFailure(t *testing.T, providers repoProviders, hint, code string, args ...string) {
	t.Helper()
	root := newRootCommandWithProviders(args, providers)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.Execute()
	if exitCode(err) != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), hint) || strings.Count(stderr.String(), "\n") != 1 {
		t.Errorf("%v: error %v, stdout %q, stderr %q", args, err, stdout.String(), stderr.String())
	}

	got := runJSONWithProviders(t, providers, true, append(args, "--json")...)
	if len(got.Repositories) != 0 || len(got.Moves) != 0 || len(got.Errors) != 1 || got.Errors[0].Code != code ||
		got.Errors[0].Path != "" || !strings.Contains(got.Errors[0].Message, hint) {
		t.Fatalf("%v: unexpected failure report: %+v", args, got)
	}
	if args[0] == "sync" && (got.Status != "incomplete" || got.Summary == nil || got.Summary["total"] != 0) {
		t.Fatalf("unexpected sync status: %+v", got)
	}
}

func TestCommandsWithoutWorkspace(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	for _, args := range [][]string{{"list"}, {"get", "git.example.org/team/project"}, {"sync", "git.example.org/team"}} {
		t.Run(args[0], func(t *testing.T) {
			checkWorkspaceFailure(t, newRepoProviders(), "ORGIT_WORKSPACE", "workspace_unavailable", args...)
		})
	}
	cmd := newSyncCommand(newRepoProviders())
	if paths, directive := cmd.ValidArgsFunction(cmd, nil, ""); len(paths) != 0 || directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("unexpected workspace completion: %v, %v", paths, directive)
	}
}

func TestWorkspaceOverrideWithoutHome(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	writeFile(t, filepath.Join(w, "project/.git/HEAD"), "ref: refs/heads/trunk")
	got := runJSON(t, false, "list", "--json")
	if len(got.Repositories) != 1 || got.Repositories[0]["path"] != "project" {
		t.Fatalf("unexpected workspace listing: %+v", got)
	}
}

func TestSyncUnreadableIgnoreFile(t *testing.T) {
	for _, kind := range []string{"directory", "dangling symlink", "symlink loop"} {
		t.Run(kind, func(t *testing.T) {
			w := filepath.Join(gitWorkspace(t), "test-secret")
			t.Setenv("ORGIT_WORKSPACE", w)
			project := testRemoteRepo("project")
			localRemote(t, project.cloneURL)
			provider := newWorkspaceProvider(project)
			notes := filepath.Join(w, "git.example.org/team/notes")
			writeFile(t, notes, "keep")
			name := filepath.Join(w, ".orgitignore")
			switch kind {
			case "directory":
				writeFile(t, filepath.Join(name, "rules"), "notes")
			case "dangling symlink":
				if err := os.Symlink("missing", name); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			case "symlink loop":
				makeLoop(t, name)
			}
			for _, args := range [][]string{{"sync", "git.example.org/team"}, {"sync", "--tidy", "git.example.org/team"}} {
				checkWorkspaceFailure(t, repoProviders{provider}, ".orgitignore", "ignore_read_failed", args...)
				checkFile(t, notes, "keep")
				checkAbsent(t, project.name.localPathAbsolute())
				checkAbsent(t, filepath.Join(w, trashDir))
			}
		})
	}
}

func TestSyncUsesResolvedWorkspace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", root)
	logger := newProgressLogger("quiet")
	logger.report = newJSONReport()
	ws, err := prepareSyncWorkspace(logger)
	if err != nil {
		t.Fatal(err)
	}
	workers := newSyncReposWorkerPool(context.Background(), ws, false, false, true, logger)
	archived := testSyncTarget("old")
	archived.isArchived = true
	writeFile(t, filepath.Join(root, archived.name.String(), "notes"), "keep")

	// All workers and the final report must use the same root as the ignore rules.
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	workers.submit(archived)
	if err := workers.wait(); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(root, archiveDir, archived.name.String(), "notes"), "keep")
	logger.report.finishSync(logger.workspace, logger.stats, nil)
	if repos := logger.report.Repositories; len(repos) != 1 || repos[0].Path != archived.name.String() {
		t.Fatalf("unexpected archive report: %+v", repos)
	}
}

func TestIgnoreFileSymlink(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "rules"), "team/ignored\n")
	if err := os.Symlink("rules", filepath.Join(root, ".orgitignore")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	patterns, err := getIgnorePatterns(root)
	if err != nil || !patterns.dirs.MatchesPath("team/ignored") {
		t.Fatalf("expected rules from the linked file, got %v", err)
	}
}
