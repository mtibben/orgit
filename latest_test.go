package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReleaseSubmodulesStopOnFailure(t *testing.T) {
	for _, stage := range []string{"sync", "update"} {
		t.Run(stage, func(t *testing.T) {
			dir := gitWorkspace(t)
			git(t, dir, "init", "-b", "trunk")
			writeFile(t, filepath.Join(dir, ".gitmodules"), "")
			c := testGetContext(dir)
			failed := false
			c.gitCommand = func(dir string, args ...string) *exec.Cmd {
				if failed {
					t.Fatalf("unexpected Git command after %s failed: %v", stage, args)
				}
				if slices.Contains(args, stage) {
					failed = true
					return testGitCommand(dir, "rev-parse", "--verify", "--quiet", "refs/heads/missing")
				}
				return testGitCommand(dir, args...)
			}
			if err := c.updateReleaseSubmodules(); !failed || !gitExitedWith(err, 1) {
				t.Fatalf("expected Git error from %s, got %v", stage, err)
			}
		})
	}
}

func TestLatestRelease(t *testing.T) {
	for _, tc := range []struct {
		name, tags, want string
	}{
		{"numeric order", "v1.9.0 v1.10.0 v2.0.0-beta.1 v1.11.0", "v1.11.0"},
		{"both spellings", "1.10.0 v1.9.0 1.9.10", "1.10.0"},
		{"zero", "0.0.0", "0.0.0"},
		{"build metadata", "v2.0.0+linux-amd64 1.9.9", "v2.0.0+linux-amd64"},
		{"tie", "v1.2.3+build.5 v1.2.3 1.2.3", "1.2.3"},
		{"reverse tie", "1.2.3 v1.2.3 v1.2.3+build.5", "1.2.3"},
		{"large versions", "v18446744073709551616.0.0 v3.0.0", "v18446744073709551616.0.0"},
		{"strict", "v2 v2.1 3.01.0 v2.3.4-rc.1+test release-2.0.0 vv2.0.0 v2.0.0^{} v1.0.0", "v1.0.0"},
		{"no stable version", "latest stable v2.0.0-alpha 4.5.6-rc", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refs strings.Builder
			refs.WriteString("bad record\nabc\trefs/heads/v99.0.0\n")
			for _, name := range strings.Fields(tc.tags) {
				fmt.Fprintf(&refs, "object-%s\trefs/tags/%s\n", name, name)
			}
			got, err := latestRelease(refs.String(), nil)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "no stable semantic version") {
					t.Fatalf("expected no stable tags, got %+v, %v", got, err)
				}
			} else if err != nil || got != (releaseTag{tc.want, "object-" + tc.want}) {
				t.Fatalf("got %+v, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestLatestOutputFailureBeforeClone(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "v1.0.0")
	c := testGetContext(getLocalDir(repo))
	c.stdout = brokenOutput{}
	if err := c.doGet(repo, "latest", false); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected output failure, got %v", err)
	}
	checkAbsent(t, c.workingDir)
}

func TestGetLatestCloneAndUpdate(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	first := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "tag", "-a", "v1.10.0", "-m", "stable")
	writeFile(t, filepath.Join(remote, "tracked"), "development")
	git(t, remote, "commit", "-am", "advance")
	git(t, remote, "branch", "v1.10.0")
	git(t, remote, "tag", "v1.9.0")
	git(t, remote, "tag", "v2.0.0-beta.1")
	git(t, remote, "tag", "latest")

	dir := getLocalDir(repo)
	c := testGetContext(dir)
	var output bytes.Buffer
	c.stdout = &output
	if err := c.doGet(repo, "latest", false); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != first || !strings.Contains(output.String(), "v1.10.0") {
		t.Fatalf("expected annotated v1.10.0 at %s, got %s and %q", first, got, output.String())
	}
	if branch := git(t, dir, "branch", "--show-current"); branch != "" {
		t.Fatalf("checked out branch %q instead of a release", branch)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "original")
	git(t, dir, "tag", "v99.0.0")
	writeFile(t, filepath.Join(dir, "tracked"), "my edit")
	writeFile(t, filepath.Join(dir, "notes"), "untracked")

	// Repeating an unchanged release must not stash local edits.
	if err := c.doGet(repo, "latest", true); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "my edit")
	checkFile(t, filepath.Join(dir, "notes"), "untracked")
	if got := git(t, dir, "stash", "list"); got != "" {
		t.Fatalf("unexpected stash %s", got)
	}

	// A tag on a commit outside the default branch must still be fetched.
	git(t, remote, "checkout", "-b", "release")
	writeFile(t, filepath.Join(remote, "tracked"), "second release")
	git(t, remote, "commit", "-am", "release")
	git(t, remote, "tag", "1.11.0")
	git(t, remote, "checkout", "trunk")
	git(t, remote, "branch", "-D", "release")
	if err := c.doGet(repo, "latest", false); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "my edit")
	if err := c.doGet(repo, "latest", true); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "second release")
	if git(t, dir, "show", "stash:tracked") != "my edit" || git(t, dir, "show", "stash^3:notes") != "untracked" {
		t.Fatal("missing local changes in stash")
	}
	if git(t, dir, "rev-parse", "v99.0.0") != first {
		t.Fatal("local tag was overwritten")
	}
	if err := c.doGet(repo, "latest", true); err != nil {
		t.Fatalf("repeating a lightweight release: %v", err)
	}
}

func TestGetLatestFailedCloneCanRetry(t *testing.T) {
	for _, tc := range []string{"not a commit", "retagged during clone", "missing submodule"} {
		t.Run(tc, func(t *testing.T) {
			gitWorkspace(t)
			repo := mustParseGitRepo("https://git.example.org/team/project.git")
			remote := localRemote(t, repo.String())
			c := testGetContext(getLocalDir(repo))
			valid := git(t, remote, "rev-parse", "HEAD")
			git(t, remote, "tag", "v1.0.0")
			switch tc {
			case "not a commit":
				git(t, remote, "tag", "-f", "v1.0.0", "HEAD:tracked")
			case "retagged during clone":
				git(t, remote, "commit", "--allow-empty", "-m", "advance")
				c.cmdEchoFunc = func(args []string, dir string) {
					if args[0] == "clone" {
						git(t, remote, "tag", "-f", "v1.0.0")
					}
				}
			case "missing submodule":
				lib := localRemote(t, "https://git.example.org/team/lib.git")
				git(t, remote, "submodule", "add", lib, "lib")
				git(t, remote, "submodule", "set-url", "lib", filepath.Join(t.TempDir(), "missing"))
				git(t, remote, "commit", "-am", "unavailable library")
				git(t, remote, "tag", "-f", "v1.0.0")
			}
			if err := c.doGet(repo, "latest", false); err == nil {
				t.Fatal("expected clone to fail")
			}
			checkAbsent(t, c.workingDir)
			if entries, err := os.ReadDir(filepath.Dir(c.workingDir)); err != nil || len(entries) != 0 {
				t.Fatalf("expected no leftover clone, got %v, %v", entries, err)
			}

			// A normal get without --update should now succeed.
			c.cmdEchoFunc = nil
			git(t, remote, "tag", "-f", "v1.0.0", valid)
			if err := c.doGet(repo, "latest", false); err != nil {
				t.Fatal(err)
			}
			checkFile(t, filepath.Join(c.workingDir, "tracked"), "original")
			if got := git(t, c.workingDir, "branch", "--show-current"); got != "" {
				t.Fatalf("expected detached release, got branch %q", got)
			}
		})
	}
}

func TestGetLatestPreservesConcurrentDestination(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "v1.0.0")
	c := testGetContext(getLocalDir(repo))
	notes := filepath.Join(c.workingDir, "notes")
	c.cmdEchoFunc = func(args []string, dir string) {
		if args[0] == "checkout" {
			writeFile(t, notes, "keep")
		}
	}
	if err := c.doGet(repo, "latest", false); err == nil {
		t.Fatal("expected a conflict with the new destination")
	}
	checkFile(t, notes, "keep")
	checkAbsent(t, filepath.Join(c.workingDir, ".git"))
}

func TestGetLatestNoRelease(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "v3.0.0-rc.1")
	git(t, remote, "tag", "release")
	c := testGetContext(getLocalDir(repo))
	if err := c.doGet(repo, "latest", false); err == nil || !strings.Contains(err.Error(), "no stable") {
		t.Fatalf("expected no release, got %v", err)
	}
	checkAbsent(t, c.workingDir)
	if err := c.doGet(repo, "", false); err != nil {
		t.Fatal(err)
	}
	git(t, c.workingDir, "tag", "v9.0.0")
	writeFile(t, filepath.Join(c.workingDir, "notes"), "local")
	if err := c.doGet(repo, "latest", true); err == nil || !strings.Contains(err.Error(), "no stable") {
		t.Fatalf("expected no remote release, got %v", err)
	}
	checkFile(t, filepath.Join(c.workingDir, "notes"), "local")
}

func TestGetLatestProtectsDetachedCommits(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "v1.0.0")
	c := testGetContext(getLocalDir(repo))
	if err := c.doGet(repo, "latest", false); err != nil {
		t.Fatal(err)
	}
	git(t, c.workingDir, "commit", "--allow-empty", "-m", "detached work")
	local := git(t, c.workingDir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(c.workingDir, "tracked"), "keep")
	for _, tag := range []string{"", "v2.0.0", "v1.0.0"} {
		if tag != "" {
			git(t, c.workingDir, "tag", "-f", tag)
		}
		if err := c.doGet(repo, "latest", true); err == nil || !strings.Contains(err.Error(), "HEAD is detached") {
			t.Fatalf("local tag %q: expected detached HEAD error, got %v", tag, err)
		}
		if got := git(t, c.workingDir, "rev-parse", "HEAD"); got != local {
			t.Fatalf("lost detached commit %s", local)
		}
		checkFile(t, filepath.Join(c.workingDir, "tracked"), "keep")
	}
}

func TestLatestOnlyResolvesExplicitGetRequests(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "branch", "latest")
	c := testGetContext(getLocalDir(repo))
	c.gitCommand = func(dir string, args ...string) *exec.Cmd {
		if args[0] == "ls-remote" || args[0] == "for-each-ref" {
			t.Fatalf("unexpected tag discovery: %v", args)
		}
		return testGitCommand(dir, args...)
	}
	if err := c.doGet(repo, "", false); err != nil {
		t.Fatal(err)
	}
	if err := c.doGet(repo, "latest", false); err != nil {
		t.Fatal(err)
	}
	// Sync calls doUpdate directly with the remote's default branch.
	if err := c.doUpdate(repo, "latest"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, c.workingDir, "branch", "--show-current"); got != "latest" {
		t.Fatalf("expected the literal latest branch, got %q", got)
	}
}

func TestGetLatestUpdateFromBranch(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	git(t, remote, "tag", "1.2.3")
	release := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "commit", "--allow-empty", "-m", "development")
	git(t, remote, "tag", "v10.0.0")
	c := testGetContext(getLocalDir(repo))
	if err := c.doGet(repo, "", false); err != nil {
		t.Fatal(err)
	}
	git(t, remote, "tag", "-d", "v10.0.0")
	git(t, c.workingDir, "commit", "--allow-empty", "-m", "local commit")
	local := git(t, c.workingDir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(c.workingDir, "tracked"), "local edit")

	if err := c.doGet(repo, "latest", true); err != nil {
		t.Fatal(err)
	}
	if got := git(t, c.workingDir, "rev-parse", "HEAD"); got != release {
		t.Fatalf("expected %s after deleting a remote tag, got %s", release, got)
	}
	if git(t, c.workingDir, "rev-parse", "trunk") != local || git(t, c.workingDir, "show", "stash:tracked") != "local edit" {
		t.Fatal("branch commit or working tree edits were lost")
	}
}

func TestGetLatestRejectsUnsafeUpdate(t *testing.T) {
	for _, tc := range []string{"locked", "conflicting tag", "not a commit", "retagged during fetch"} {
		t.Run(tc, func(t *testing.T) {
			gitWorkspace(t)
			repo := mustParseGitRepo("https://git.example.org/team/project.git")
			remote := localRemote(t, repo.String())
			c := testGetContext(getLocalDir(repo))
			if err := c.doGet(repo, "", false); err != nil {
				t.Fatal(err)
			}
			before := git(t, c.workingDir, "rev-parse", "HEAD")
			git(t, remote, "commit", "--allow-empty", "-m", "next")
			git(t, remote, "tag", "v1.0.0")
			writeFile(t, filepath.Join(c.workingDir, "notes"), "keep")
			switch tc {
			case "locked":
				writeFile(t, filepath.Join(c.workingDir, ".git/index.lock"), "locked")
			case "conflicting tag":
				git(t, c.workingDir, "tag", "v1.0.0")
			case "not a commit":
				git(t, remote, "tag", "-f", "v1.0.0", "HEAD:tracked")
			case "retagged during fetch":
				c.cmdEchoFunc = func(args []string, dir string) {
					if args[0] == "fetch" {
						git(t, remote, "tag", "-f", "v1.0.0", before)
					}
				}
			}
			if err := c.doGet(repo, "latest", true); err == nil {
				t.Fatal("unsafe update succeeded")
			}
			if tc == "conflicting tag" && git(t, c.workingDir, "rev-parse", "v1.0.0") != before {
				t.Fatal("overwrote a conflicting local tag")
			}
			if git(t, c.workingDir, "rev-parse", "HEAD") != before || git(t, c.workingDir, "stash", "list") != "" {
				t.Fatal("altered checkout or stash on failure")
			}
			checkFile(t, filepath.Join(c.workingDir, "notes"), "keep")
		})
	}
}

func TestGetLatestSubmoduleURLChange(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	oldLib := localRemote(t, "https://git.example.org/team/old.git")
	newLib := localRemote(t, "https://git.example.org/team/new.git")
	writeFile(t, filepath.Join(newLib, "tracked"), "new library")
	git(t, newLib, "commit", "-am", "new library")
	git(t, remote, "submodule", "add", oldLib, "lib")
	git(t, remote, "commit", "-m", "initial library")
	git(t, remote, "tag", "1.0.0")
	c := testGetContext(getLocalDir(repo))
	if err := c.doGet(repo, "latest", false); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(c.workingDir, "lib/tracked"), "original")
	git(t, remote, "submodule", "set-url", "lib", newLib)
	git(t, remote, "submodule", "update", "--remote", "lib")
	git(t, remote, "commit", "-am", "change library")
	git(t, remote, "tag", "2.0.0")
	if err := c.doGet(repo, "latest", true); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(c.workingDir, "lib/tracked"), "new library")
}

func TestGetLatestNestedSubmoduleURLChange(t *testing.T) {
	for _, tc := range []string{"update", "retry after top-level checkout"} {
		t.Run(tc, func(t *testing.T) {
			gitWorkspace(t)
			repo := mustParseGitRepo("https://git.example.org/team/project.git")
			remote := localRemote(t, repo.String())
			parent := localRemote(t, "https://git.example.org/team/parent.git")
			oldLib := localRemote(t, "https://git.example.org/team/old.git")
			newLib := localRemote(t, "https://git.example.org/team/new.git")
			writeFile(t, filepath.Join(newLib, "tracked"), "new library")
			git(t, newLib, "commit", "-am", "new library")
			git(t, parent, "submodule", "add", oldLib, "nested lib")
			git(t, parent, "commit", "-m", "initial library")
			git(t, remote, "submodule", "add", parent, "parent lib")
			git(t, remote, "commit", "-m", "initial parent")
			git(t, remote, "tag", "1.0.0")
			c := testGetContext(getLocalDir(repo))
			if err := c.doGet(repo, "latest", false); err != nil {
				t.Fatal(err)
			}
			nested := filepath.Join(c.workingDir, "parent lib", "nested lib")
			checkFile(t, filepath.Join(nested, "tracked"), "original")

			git(t, parent, "submodule", "set-url", "nested lib", newLib)
			git(t, parent, "submodule", "update", "--remote", "nested lib")
			git(t, parent, "commit", "-am", "change library")
			git(t, remote, "submodule", "update", "--remote", "parent lib")
			git(t, remote, "commit", "-am", "change parent")
			git(t, remote, "tag", "2.0.0")
			if tc == "retry after top-level checkout" {
				git(t, c.workingDir, "fetch", "--no-recurse-submodules", "origin", "tag", "2.0.0")
				git(t, c.workingDir, "checkout", "--detach", "--no-recurse-submodules", "2.0.0")
			}
			if err := c.doGet(repo, "latest", true); err != nil {
				t.Fatal(err)
			}
			checkFile(t, filepath.Join(nested, "tracked"), "new library")
			if got := git(t, nested, "remote", "get-url", "origin"); got != newLib {
				t.Fatalf("nested origin = %q, want %q", got, newLib)
			}
			if got := git(t, c.workingDir, "status", "--porcelain"); got != "" {
				t.Fatalf("dirty checkout after update: %s", got)
			}
		})
	}
}
