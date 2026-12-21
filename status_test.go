package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRepoStatus(t *testing.T) {
	// The original path following a rename can itself look like a status record.
	data := "# branch.oid (initial)\x00# branch.head topic/test\x00# branch.ab +12 -34\x00" +
		"# future.header value\x002 R. N... 100644 100644 100644 a b R100 new\x00? old\x00" +
		"1 MM N... 100644 100644 100644 a b file\x001 .D N... 100644 100644 000000 a b gone\x00" +
		"u UU N... 100644 100644 100644 100644 a b c conflict\x00? line\nbreak\x00! ignored\x00"
	got, err := parseRepoStatus(data)
	if err != nil {
		t.Fatal(err)
	}
	want := repoStatus{branch: "topic/test", ahead: 12, behind: 34, staged: 2, modified: 2, conflicted: 1, untracked: 1}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got.summary() != "↑12 ↓34, 2 staged, 2 modified, 1 untracked, 1 conflicted" {
		t.Errorf("unexpected summary %q", got.summary())
	}
	for _, invalid := range []string{"? truncated", "1 .\x00", "2 R. new\x00", "# branch.ab broken\x00"} {
		if _, err := parseRepoStatus(invalid); err == nil {
			t.Errorf("accepted malformed record %q", invalid)
		}
	}
}

func TestRepoStatusWorkingTree(t *testing.T) {
	w := gitWorkspace(t)
	dir := filepath.Join(w, "project")
	git(t, w, "init", "-b", "topic/feature", dir)
	check := func(want repoStatus) {
		t.Helper()
		got, err := readRepoStatus(context.Background(), dir, true)
		if err != nil || got != want {
			t.Fatalf("got %+v, %v, want %+v", got, err, want)
		}
	}
	check(repoStatus{branch: "topic/feature"})
	for _, name := range []string{"both", "old name", "deleted"} {
		writeFile(t, filepath.Join(dir, name), name)
	}
	writeFile(t, filepath.Join(dir, ".gitignore"), "ignored\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "initial")
	git(t, dir, "mv", "old name", "new name")
	writeFile(t, filepath.Join(dir, "both"), "staged")
	git(t, dir, "add", "both")
	writeFile(t, filepath.Join(dir, "both"), "modified again")
	if err := os.Remove(filepath.Join(dir, "deleted")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "ignored"), "ignored")
	writeFile(t, filepath.Join(dir, "untracked/a"), "first")
	writeFile(t, filepath.Join(dir, "untracked/b"), "second")
	check(repoStatus{branch: "topic/feature", staged: 2, modified: 2, untracked: 2})
}

func TestRepoStatusConflict(t *testing.T) {
	w := gitWorkspace(t)
	dir := filepath.Join(w, "project")
	git(t, w, "init", "-b", "main", dir)
	writeFile(t, filepath.Join(dir, "file"), "base\n")
	git(t, dir, "add", "file")
	git(t, dir, "commit", "-m", "base")
	git(t, dir, "checkout", "-b", "topic")
	writeFile(t, filepath.Join(dir, "file"), "topic\n")
	git(t, dir, "commit", "-am", "topic")
	git(t, dir, "checkout", "main")
	writeFile(t, filepath.Join(dir, "file"), "main\n")
	git(t, dir, "commit", "-am", "main")
	merge := exec.Command("git", "merge", "topic")
	merge.Dir = dir
	if err := merge.Run(); err == nil {
		t.Fatal("expected a merge conflict")
	}
	got, err := readRepoStatus(context.Background(), dir, true)
	if err != nil || got != (repoStatus{branch: "main", conflicted: 1}) || !got.dirty() {
		t.Fatalf("expected one conflict, got %+v, %v", got, err)
	}
}

func TestRepoStatusUsesLocalUpstream(t *testing.T) {
	gitWorkspace(t)
	repo := mustParseGitRepo("https://git.example.org/team/project.git")
	remote := localRemote(t, repo.String())
	if err := getProject(t, repo, false); err != nil {
		t.Fatal(err)
	}
	dir := getLocalDir(repo)
	check := func(summary string) {
		t.Helper()
		got, err := readRepoStatus(context.Background(), dir, true)
		if err != nil || got.branch != "trunk" || got.dirty() || got.summary() != summary {
			t.Fatalf("got %+v, %v, want clean worktree with status %q", got, err, summary)
		}
	}
	git(t, remote, "commit", "--allow-empty", "-m", "upstream")
	check("clean") // No fetch during status.
	git(t, dir, "fetch", "origin")
	check("↓1")
	git(t, dir, "commit", "--allow-empty", "-m", "local")
	check("↑1 ↓1")
	if got := listOutput(t, "--status", "--dirty"); got != "REPOSITORY BRANCH STATUS" {
		t.Errorf("clean diverged branch passed --dirty: %q", got)
	}
	git(t, dir, "merge", "--no-edit", "origin/trunk")
	check("↑2")
	writeFile(t, filepath.Join(dir, "new"), "untracked")
	if got := listOutput(t, "--status", "--dirty"); !strings.HasSuffix(got, "trunk ↑2, 1 untracked") {
		t.Errorf("missing divergence or changes: %q", got)
	}
}

func TestListStatusCancelled(t *testing.T) {
	w := gitWorkspace(t)
	git(t, w, "init", filepath.Join(w, "project"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out strings.Builder
	if err := (listOptions{status: true}).list(ctx, w, &out); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatalf("got output %q and error %v", out.String(), err)
	}
}

func rawListOutput(t *testing.T, flags ...string) string {
	t.Helper()
	cmd := newListCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs(flags)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// Normalize column padding while keeping the row order and line breaks.
func listOutput(t *testing.T, flags ...string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(rawListOutput(t, flags...), "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.Join(lines, "\n")
}

func TestListStatusFlagsAndOrder(t *testing.T) {
	w := gitWorkspace(t)
	paths := []string{"team/z", "team/space here", "team/a", "team-extra/lib", ".archive/team/old", ".trash/gone"}
	for _, name := range paths {
		git(t, w, "init", "-b", "main", filepath.Join(w, name))
	}
	detached := filepath.Join(w, "team/z")
	git(t, detached, "commit", "--allow-empty", "-m", "initial")
	git(t, detached, "checkout", "--detach")
	oid := git(t, detached, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(w, "team/space here/file"), "new")
	writeFile(t, filepath.Join(w, ".archive/team/old/file"), "archive")
	const header = "REPOSITORY BRANCH STATUS\n"
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"sorted", []string{"--status"}, header + "team-extra/lib main clean\nteam/a main clean\nteam/space here main 1 untracked\nteam/z detached@" + oid[:12] + " clean"},
		{"dirty", []string{"--status", "--dirty"}, header + "team/space here main 1 untracked"},
		{"archived", []string{"--status", "--dirty", "--archived", "--full-path"}, header + filepath.Join(w, ".archive/team/old") + " main 1 untracked"},
		{"paths", []string{}, "team-extra/lib\nteam/a\nteam/space here\nteam/z"},
		{"dirty paths", []string{"--dirty"}, "team/space here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := listOutput(t, tc.flags...); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestListDirtyWhenGitHidesUntrackedFiles(t *testing.T) {
	w := gitWorkspace(t)
	git(t, w, "config", "--global", "status.showUntrackedFiles", "no")
	for _, name := range []string{"project", "ignored-only", "clean"} {
		git(t, w, "init", "-b", "main", filepath.Join(w, name))
	}
	writeFile(t, filepath.Join(w, "project/new/one"), "first")
	writeFile(t, filepath.Join(w, "project/new/two"), "second")
	writeFile(t, filepath.Join(w, "ignored-only/.git/info/exclude"), "build/\n")
	writeFile(t, filepath.Join(w, "ignored-only/build/output"), "ignored")

	if got := listOutput(t, "--dirty"); got != "project" {
		t.Errorf("dirty paths = %q, want only project", got)
	}
	const want = "REPOSITORY BRANCH STATUS\nproject main 2 untracked"
	if got := listOutput(t, "--dirty", "--status"); got != want {
		t.Errorf("dirty status = %q, want %q", got, want)
	}
}

func TestListStatusErrorKeepsOtherRows(t *testing.T) {
	w := gitWorkspace(t)
	writeFile(t, filepath.Join(w, "broken/.git/file"), "invalid")
	git(t, w, "init", "-b", "main", filepath.Join(w, "valid"))
	cmd := newListCommand()
	var out, diagnostics strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&diagnostics)
	cmd.SetArgs([]string{"--status"})
	if err := cmd.Execute(); err == nil || !strings.Contains(diagnostics.String(), "broken") {
		t.Fatalf("missing error for broken repository: %v, %q", err, diagnostics.String())
	}
	if strings.Contains(out.String(), "broken") || !strings.Contains(out.String(), "valid") {
		t.Fatalf("unexpected status output %q", out.String())
	}
}

func TestListStatusMissingArchive(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	if got := listOutput(t, "--status", "--archived"); got != "REPOSITORY BRANCH STATUS" {
		t.Errorf("unexpected empty archive: %q", got)
	}
}

func TestListUsesGitOnlyForStatusOrDirty(t *testing.T) {
	w := gitWorkspace(t)
	git(t, w, "init", filepath.Join(w, "project"))
	t.Setenv("PATH", t.TempDir())
	if got := listOutput(t); got != "project" {
		t.Errorf("plain list without Git: %q", got)
	}
	for _, flag := range []string{"--status", "--dirty"} {
		cmd := newListCommand()
		var out, diagnostics strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&diagnostics)
		cmd.SetArgs([]string{flag})
		if err := cmd.Execute(); err == nil || !strings.Contains(diagnostics.String(), "project") {
			t.Errorf("expected missing Git error for %s: %v, %q", flag, err, diagnostics.String())
		}
	}
}

func TestListStatusQuotesControlCharacters(t *testing.T) {
	w := gitWorkspace(t)
	dir := filepath.Join(w, "two\tcolumns")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Skipf("filesystem does not support a tab in a directory name: %v", err)
	}
	git(t, dir, "init", "-b", "main")
	if got := listOutput(t, "--status"); got != "REPOSITORY BRANCH STATUS\n\"two\\tcolumns\" main clean" {
		t.Errorf("unexpected table: %q", got)
	}
}

func TestListStatusAcrossWorkerBatches(t *testing.T) {
	w := gitWorkspace(t)
	var want strings.Builder
	want.WriteString("REPOSITORY BRANCH STATUS")
	for i := range listWorkerLimit + 4 {
		name := fmt.Sprintf("project-%02d", i)
		git(t, w, "init", "-b", "main", filepath.Join(w, name))
		fmt.Fprintf(&want, "\n%s main clean", name)
	}
	if got := listOutput(t, "--status"); got != want.String() {
		t.Errorf("got %q, want %q", got, want.String())
	}
	got := runJSON(t, false, "list", "--json", "--status")
	if len(got.Repositories) != listWorkerLimit+4 {
		t.Fatalf("unexpected number of rows: %d", len(got.Repositories))
	}
	for i, row := range got.Repositories {
		if row["path"] != fmt.Sprintf("project-%02d", i) || row["branch"] != "main" || row["dirty"] != false {
			t.Errorf("unexpected row %d: %v", i, row)
		}
	}
}
