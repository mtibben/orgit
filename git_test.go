package main

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Use local remotes and isolate Git from the developer's credentials, signing
// settings, hooks and URL rewrites. Any unexpected network transport must fail.
func gitWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", workspace)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("LC_ALL", "C")
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_CONFIG_PARAMETERS"} {
		if _, ok := os.LookupEnv(key); ok {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	git(t, workspace, "config", "--global", "user.name", "Test User")
	git(t, workspace, "config", "--global", "user.email", "test@example.org")
	return workspace
}

func runFixtureGit(t *testing.T, dir string, args ...string) ([]byte, error) {
	t.Helper()
	ctx := context.Background()
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runFixtureGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func checkFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Errorf("reading %s: got %q, %v, want %q", path, data, err, want)
	}
}

func checkAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("expected %s to be absent, got %v", path, err)
	}
}

func localRemote(t *testing.T, cloneURL string) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-b", "trunk")
	writeFile(t, filepath.Join(dir, "tracked"), "original")
	git(t, dir, "add", "tracked")
	git(t, dir, "commit", "-m", "initial")
	git(t, dir, "config", "--global", "url."+dir+".insteadOf", cloneURL)
	return dir
}

func testGitCommand(dir string, args ...string) *exec.Cmd {
	return newGitCommand(context.Background(), dir, args...)
}

func testGetContext(dir string) getCmdContext {
	return getCmdContext{
		workingDir: dir,
		gitCommand: testGitCommand,
		stdout:     io.Discard,
		stderr:     io.Discard,
	}
}

func getProject(t *testing.T, repo *url.URL, update bool) error {
	t.Helper()
	c := testGetContext(getLocalDir(repo))
	return c.doGet(repo, "", update)
}

func TestDefaultBranchDiscovery(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "branch", "-m", "release/stable")
	if err := newRootCommand([]string{"get", repo.String()}).Execute(); exitCode(err) != 0 {
		t.Fatal(err)
	}
	dir := getLocalDir(repo)
	// Trace only orgit's Git commands, keeping the fixture checks independent.
	c := getCmdContext{workingDir: dir, gitCommand: func(dir string, args ...string) *exec.Cmd {
		cmd := testGitCommand(dir, args...)
		cmd.Env = append(cmd.Environ(), "GIT_TRACE=1")
		return cmd
	}}

	// A checkout without origin/HEAD needs to repair the local symbolic ref.
	git(t, dir, "remote", "set-head", "origin", "--delete")
	if branch, err := c.getDefaultBranchName(); err != nil || branch != "release/stable" {
		t.Errorf("recover missing origin/HEAD: got %q, %v", branch, err)
	}
	if got := git(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD"); got != "refs/remotes/origin/release/stable" {
		t.Fatalf("unexpected origin/HEAD: %q", got)
	}

	// The cached branch remains usable offline. Without it, fail closed.
	git(t, dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing"))
	if branch, err := c.getDefaultBranchName(); err != nil || branch != "release/stable" {
		t.Fatalf("cached origin/HEAD: got %q, %v", branch, err)
	}
	git(t, dir, "remote", "set-head", "origin", "--delete")
	branch, err := c.getDefaultBranchName()
	if err == nil || branch != "" || !strings.Contains(err.Error(), "symbolic-ref") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("missing origin/HEAD and unavailable remote: got %q, %v", branch, err)
	}
}

func TestGetUpdateWithGitTrace(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	localRemote(t, repo.String())
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	dir := getLocalDir(repo)
	git(t, dir, "checkout", "-b", "topic")
	git(t, dir, "remote", "set-head", "origin", "--delete")
	writeFile(t, filepath.Join(dir, "tracked"), "local edit")

	t.Setenv("GIT_TRACE", "1")
	if err := getProject(t, repo, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TRACE", "0")
	if branch := git(t, dir, "branch", "--show-current"); branch != "trunk" {
		t.Fatalf("checked out %q, want trunk", branch)
	}
	if got := git(t, dir, "show", "stash:tracked"); got != "local edit" {
		t.Fatalf("stashed tracked file = %q", got)
	}
}

func TestDefaultBranchEmptyRepository(t *testing.T) {
	dir := gitWorkspace(t)
	git(t, dir, "init", "-b", "trunk")
	t.Setenv("GIT_TRACE", "1")
	c := getCmdContext{workingDir: dir, gitCommand: testGitCommand}
	if _, err := c.getDefaultBranchName(); !errors.Is(err, errNoCommits) {
		t.Fatalf("expected no commits, got %v", err)
	}
}

func TestUpdateUnbornBranchWithoutDiagnostics(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := t.TempDir()
	git(t, remote, "init", "-b", "trunk")
	git(t, remote, "config", "--global", "url."+remote+".insteadOf", repo.String())
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	c := testGetContext(getLocalDir(repo))
	// Git's human-readable diagnostics may be translated or unavailable.
	c.gitCommand = func(dir string, args ...string) *exec.Cmd {
		cmd := testGitCommand(dir, args...)
		cmd.Stderr = io.Discard
		return cmd
	}
	if _, err := c.getDefaultBranchName(); !errors.Is(err, errNoCommits) {
		t.Errorf("default branch lookup: got %v, want no commits", err)
	}
	if err := c.doUpdate(repo, "trunk"); !errors.Is(err, errNoCommits) {
		t.Errorf("update: got %v, want no commits", err)
	}
}

func TestUpdateUnresolvedHeadWithExistingBranch(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	localRemote(t, repo.String())
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	c := testGetContext(getLocalDir(repo))
	c.gitCommand = func(dir string, args ...string) *exec.Cmd {
		if args[0] == "rev-parse" {
			return testGitCommand(dir, "rev-parse", "--verify", "--quiet", "refs/heads/missing")
		}
		return testGitCommand(dir, args...)
	}
	// An unresolved HEAD alone doesn't prove the branch is unborn.
	var exitErr *exec.ExitError
	if err := c.doGet(repo, "trunk", true); !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected the revision lookup error, got %v", err)
	}
}

func TestUpdateStopsOnHeadInspectionFailure(t *testing.T) {
	for _, tc := range []struct {
		name, ref     string
		afterCheckout bool
	}{
		{"before stash", "trunk", false},
		{"before merge", "trunk", true},
		{"before release lookup", "latest", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitWorkspace(t)
			repo := mustParseGitRepo("https://git.example.org/team/project.git")
			remote := localRemote(t, repo.String())
			git(t, remote, "tag", "v1.0.0")
			if err := getProject(t, repo, false); err != nil {
				t.Fatal(err)
			}
			dir := getLocalDir(repo)
			if !tc.afterCheckout {
				git(t, dir, "checkout", "--detach", "HEAD")
				writeFile(t, filepath.Join(dir, "tracked"), "keep")
			}
			c := testGetContext(dir)
			checkedOut := false
			c.gitCommand = func(dir string, args ...string) *exec.Cmd {
				if args[0] == "checkout" {
					checkedOut = true
				}
				if checkedOut == tc.afterCheckout && args[0] == "rev-parse" {
					return testGitCommand(dir, "rev-parse", "--verify", "refs/heads/missing")
				}
				if args[0] == "merge" || args[0] == "ls-remote" {
					t.Errorf("unexpected command after failed HEAD check: %v", args)
				}
				return testGitCommand(dir, args...)
			}
			err := c.doGet(repo, tc.ref, true)
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 128 {
				t.Errorf("expected HEAD inspection failure, got %v", err)
			}
			if checkedOut != tc.afterCheckout {
				t.Errorf("checkout attempted = %t, want %t", checkedOut, tc.afterCheckout)
			}
			if !tc.afterCheckout {
				checkFile(t, filepath.Join(dir, "tracked"), "keep")
				if got := git(t, dir, "stash", "list"); got != "" {
					t.Errorf("unexpected stash: %s", got)
				}
			}
		})
	}
}

func TestGetUpdatePreservesLocalChanges(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	dir := getLocalDir(repo)
	git(t, dir, "checkout", "-b", "topic")
	writeFile(t, filepath.Join(dir, "tracked"), "local edit")
	writeFile(t, filepath.Join(dir, "notes"), "untracked")
	writeFile(t, filepath.Join(remote, "tracked"), "upstream")
	git(t, remote, "commit", "-am", "upstream change")
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "local edit")
	checkFile(t, filepath.Join(dir, "notes"), "untracked")

	git(t, dir, "remote", "set-url", "origin", "https://git.example.org/old.git")
	if err := getProject(t, repo, true); err != nil {
		t.Fatal(err)
	}
	if branch := git(t, dir, "branch", "--show-current"); branch != "trunk" {
		t.Errorf("checked out %q, want trunk", branch)
	}
	if got := git(t, dir, "config", "remote.origin.url"); got != repo.String() {
		t.Errorf("origin = %q, want %q", got, repo)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "upstream")
	checkAbsent(t, filepath.Join(dir, "notes"))
	if got := git(t, dir, "show", "stash:tracked"); got != "local edit" {
		t.Errorf("stashed tracked file = %q", got)
	}
	if got := git(t, dir, "show", "stash^3:notes"); got != "untracked" {
		t.Errorf("stashed untracked file = %q", got)
	}
}

func TestGetRefusesUnsafeUpdates(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	dir := getLocalDir(repo)
	writeFile(t, filepath.Join(dir, "notes"), "keep")
	if err := getProject(t, repo, true); err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Fatalf("expected non-repository error, got %v", err)
	}
	localRemote(t, repo.String())
	git(t, dir, "init", "-b", "trunk")
	git(t, dir, "remote", "add", "origin", repo.String())
	git(t, dir, "fetch", "origin")
	git(t, dir, "remote", "set-head", "origin", "trunk")
	git(t, dir, "checkout", "--detach", "origin/trunk")
	lock := filepath.Join(dir, ".git", "index.lock")
	writeFile(t, lock, "busy")
	if err := getProject(t, repo, true); err == nil || !strings.Contains(err.Error(), "index.lock") {
		t.Fatalf("expected index lock error, got %v", err)
	}
	checkFile(t, lock, "busy")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TRACE", "1")
	if err := getProject(t, repo, true); err == nil || !strings.Contains(err.Error(), "HEAD is detached") {
		t.Fatalf("expected detached HEAD error, got %v", err)
	}
	checkFile(t, filepath.Join(dir, "notes"), "keep")
}

func TestGetUpdateRejectsDivergedHistory(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	dir := getLocalDir(repo)
	writeFile(t, filepath.Join(dir, "tracked"), "local")
	git(t, dir, "commit", "-am", "local change")
	localHead := git(t, dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(remote, "tracked"), "upstream")
	git(t, remote, "commit", "-am", "remote change")

	if err := getProject(t, repo, true); err == nil || !strings.Contains(err.Error(), "fast-forwarding") {
		t.Fatalf("expected a fast-forward error, got %v", err)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != localHead {
		t.Errorf("local commit changed from %s to %s", localHead, got)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "local")
}

func TestGitCommandLine(t *testing.T) {
	args := []string{"clone", "--recursive", "--", "https://git.example.org/team/project.git", "team's $workspace"}
	want := `git clone --recursive -- https://git.example.org/team/project.git 'team'\''s $workspace'`
	if got := gitCommandLine(args); got != want {
		t.Errorf("displayed command = %q, want %q", got, want)
	}
}

func TestGitCheckoutWithoutShell(t *testing.T) {
	workspace := gitWorkspace(t)
	dir := filepath.Join(workspace, "project's $workspace")
	git(t, workspace, "init", "-b", "trunk", dir)
	git(t, dir, "commit", "--allow-empty", "-m", "initial")
	const ref = "topic/it's-$HOME;build@25%"
	git(t, dir, "branch", ref)

	// Only Git is on PATH. Both checkout and the HEAD probe are builtins.
	bin := t.TempDir()
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(bin, filepath.Base(exe))); err != nil {
		t.Skipf("cannot isolate Git on PATH: %v", err)
	}
	t.Setenv("PATH", bin)
	ctx := context.Background()
	for _, tt := range []struct {
		name    string
		command func(dir string, args ...string) *exec.Cmd
	}{
		{"get", testGitCommand},
		{"json", func(dir string, args ...string) *exec.Cmd { return nonInteractiveGitCommand(ctx, dir, args...) }},
		{"sync", func(dir string, args ...string) *exec.Cmd { return syncGitCommand(ctx, dir, args...) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			git(t, dir, "checkout", "trunk")
			c := testGetContext(dir)
			c.gitCommand = tt.command
			if err := c.checkout(ref); err != nil {
				t.Fatal(err)
			}
			if detached, err := c.isDetachedHead(); err != nil || detached {
				t.Fatalf("expected an attached HEAD, got detached=%t, err=%v", detached, err)
			}
			if got := git(t, dir, "branch", "--show-current"); got != ref {
				t.Fatalf("checked out %q, want %q", got, ref)
			}
		})
	}
}

func TestGetChecksOutRefInClone(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "v1.0.0")
	git(t, remote, "branch", "topic")
	first := git(t, remote, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(remote, "tracked"), "new")
	git(t, remote, "commit", "-am", "advance trunk")

	// A checkout in the calling directory would also succeed here.
	caller := t.TempDir()
	git(t, caller, "init", "-b", "caller")
	git(t, caller, "commit", "--allow-empty", "-m", "caller")
	git(t, caller, "tag", "v1.0.0")
	git(t, caller, "branch", "topic")
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(caller); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(prev); err != nil {
			t.Fatal(err)
		}
	})

	for _, ref := range []string{"v1.0.0", "topic", first, "missing"} {
		t.Run(ref, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "project's clone")
			c := testGetContext(dest)
			err := c.doGet(repo, ref, false)
			if branch := git(t, caller, "branch", "--show-current"); branch != "caller" {
				t.Fatalf("checkout changed the calling repository to %q", branch)
			}
			if ref == "missing" {
				if err == nil || !strings.Contains(err.Error(), dest) {
					t.Fatalf("expected checkout error in %q, got %v", dest, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := git(t, dest, "rev-parse", "HEAD"); got != first {
				t.Errorf("HEAD = %s, want %s", got, first)
			}
			if c.workingDir != dest {
				t.Errorf("working directory = %q, want %q", c.workingDir, dest)
			}
		})
	}
}

func TestGetSubmodulesFollowRequestedRef(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	lib := localRemote(t, "https://git.example.org/team/lib.git")
	first := git(t, lib, "rev-parse", "HEAD")
	git(t, remote, "submodule", "add", lib, "lib")
	git(t, remote, "commit", "-m", "pin first revision")
	git(t, remote, "tag", "v1")
	pinned := git(t, remote, "rev-parse", "HEAD")

	writeFile(t, filepath.Join(lib, "tracked"), "new revision")
	git(t, lib, "commit", "-am", "advance library")
	latest := git(t, lib, "rev-parse", "HEAD")
	git(t, remote, "submodule", "update", "--remote")
	git(t, remote, "commit", "-am", "advance library pin")

	for _, tc := range []struct {
		name, ref, want string
		update          bool
	}{
		{"default", "", latest, false},
		{"tag", "v1", first, false},
		{"update to commit", pinned, first, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "project")
			c := testGetContext(dest)
			if tc.update {
				if err := c.doGet(repo, "", false); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.doGet(repo, tc.ref, tc.update); err != nil {
				t.Fatal(err)
			}
			if got := git(t, filepath.Join(dest, "lib"), "rev-parse", "HEAD"); got != tc.want {
				t.Errorf("submodule HEAD = %s, want %s", got, tc.want)
			}
			if status := git(t, dest, "status", "--porcelain"); status != "" {
				t.Errorf("dirty checkout: %s", status)
			}
		})
	}

	// The default branch now has a dependency unavailable to this user.
	// A clone of v1 should never try to initialize it.
	git(t, remote, "submodule", "set-url", "lib", "https://git.example.org/team/unavailable.git")
	git(t, remote, "commit", "-am", "change library URL")
	git(t, remote, "tag", "unavailable")
	for _, ref := range []string{"v1", "unavailable"} {
		t.Run("unavailable default/"+ref, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "project")
			c := testGetContext(dest)
			err := c.doGet(repo, ref, false)
			if ref == "unavailable" {
				if err == nil || !strings.Contains(err.Error(), "submodule update") {
					t.Fatalf("expected submodule update failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkFile(t, filepath.Join(dest, "lib/tracked"), "original")
		})
	}
}

func TestGetUpdateToTagSkipsUpstreamMerge(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "v1")
	writeFile(t, filepath.Join(remote, "tracked"), "newer")
	git(t, remote, "commit", "-am", "advance trunk")
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	c := testGetContext(getLocalDir(repo))
	if err := c.doGet(repo, "v1", true); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(c.workingDir, "tracked"), "original")
}

func mustParseGitRepo(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}
