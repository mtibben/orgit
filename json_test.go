package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Decode the wire format separately so missing keys (including zero values),
// unexpected fields and terminal output fail the contract tests.
type commandOutput struct {
	Status       string           `json:"status"`
	Summary      map[string]int   `json:"summary"`
	Repositories []map[string]any `json:"repositories"`
	Moves        []jsonMove       `json:"moves"`
	Errors       []jsonError      `json:"errors"`
}

func decodeOutput(t *testing.T, data []byte) commandOutput {
	t.Helper()
	var got commandOutput
	if err := json.Unmarshal(data, &got); err != nil || got.Repositories == nil || got.Errors == nil {
		t.Fatalf("expected one document with arrays, got %q (%v)", data, err)
	}
	for _, e := range got.Errors {
		if e.Code == "" || e.Message == "" {
			t.Fatalf("missing error details in %s", data)
		}
	}
	return got
}

func runJSON(t *testing.T, wantError bool, args ...string) commandOutput {
	t.Helper()
	return runJSONWithProviders(t, newRepoProviders(), wantError, args...)
}

func runJSONWithProviders(t *testing.T, providers repoProviders, wantError bool, args ...string) commandOutput {
	t.Helper()
	root := newRootCommandWithProviders(args, providers)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.Execute()
	wantCode := 0
	if wantError {
		wantCode = 1
	}
	if exitCode(err) != wantCode || stderr.Len() != 0 || strings.Contains(stdout.String(), "test-secret") {
		t.Fatalf("%v: error %v, stdout %q, stderr %q", args, err, stdout.String(), stderr.String())
	}
	got := decodeOutput(t, stdout.Bytes())
	if (len(got.Errors) > 0) != wantError {
		t.Fatalf("unexpected errors for %v: %+v", args, got)
	}
	return got
}

func TestJSONInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		{"list", "--tree", "--json"}, {"list", "--json", "test-secret"},
		{"get", "--json"}, {"sync", "--json"}, {"sync", "--json", "--unknown"},
	} {
		got := runJSON(t, true, args...)
		if len(got.Repositories) != 0 || got.Errors[0].Code != "invalid_arguments" {
			t.Errorf("unexpected usage error for %v: %+v", args, got)
		}
	}
}

func TestJSONFlagErrors(t *testing.T) {
	for _, command := range []string{"get", "list", "sync"} {
		for _, flags := range [][]string{
			{"--unknown", "--json"},
			{"--json", "--unknown"},
			{"--unknown", "--json=true"},
			{"--unknown", "--json=false", "--json"},
		} {
			t.Run(command+"/"+strings.Join(flags, " "), func(t *testing.T) {
				got := runJSON(t, true, append([]string{command}, flags...)...)
				if len(got.Repositories) != 0 || len(got.Errors) != 1 || got.Errors[0].Code != "invalid_arguments" {
					t.Fatalf("unexpected flag error: %+v", got)
				}
			})
		}
	}
}

func TestTextFlagErrors(t *testing.T) {
	for _, args := range [][]string{
		{"list", "--unknown", "--", "--json"},
		{"get", "--unknown", "--json=false"},
		{"get", "--json", "--unknown", "--json=false"},
		{"sync", "--unknown", "--log-level", "--json"},
	} {
		root := newRootCommand(args)
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		if err := root.Execute(); err == nil || !strings.Contains(stderr.String(), "unknown flag") || json.Valid(stdout.Bytes()) {
			t.Errorf("%v: got %v, stdout %q, stderr %q", args, err, stdout.String(), stderr.String())
		}
	}
}

func TestJSONList(t *testing.T) {
	w := gitWorkspace(t)
	if got := runJSON(t, false, "list", "--json"); len(got.Repositories) != 0 {
		t.Fatal(got)
	}
	for _, name := range []string{"team/b", "team/a", ".archive/team/old"} {
		git(t, w, "init", "-b", "trunk", filepath.Join(w, name))
	}
	writeFile(t, filepath.Join(w, "team/b/file"), "new")
	git(t, filepath.Join(w, "team/b"), "add", "file")
	writeFile(t, filepath.Join(w, "team/b/file"), "changed again")
	writeFile(t, filepath.Join(w, "team/b/other"), "new")
	got := runJSON(t, false, "list", "--json", "--status", "--dirty")
	want := []map[string]any{{
		"path": "team/b", "branch": "trunk", "dirty": true, "staged": 1.0, "modified": 1.0,
		"untracked": 1.0, "conflicted": 0.0, "ahead": 0.0, "behind": 0.0,
	}}
	if !reflect.DeepEqual(got.Repositories, want) {
		t.Fatalf("unexpected status: %+v", got)
	}
	bad := filepath.Join(w, "team/broken/.git")
	if err := os.MkdirAll(bad, 0755); err != nil {
		t.Fatal(err)
	}
	got = runJSON(t, true, "list", "--status", "--json")
	if len(got.Repositories) != 2 || got.Repositories[0]["dirty"] != false || got.Errors[0].Path != "team/broken" || got.Errors[0].Code != "status_failed" {
		t.Fatalf("lost partial results: %+v", got)
	}
	t.Setenv("PATH", t.TempDir())
	got = runJSON(t, false, "list", "--json")
	want = []map[string]any{{"path": "team/a"}, {"path": "team/b"}, {"path": "team/broken"}}
	if !reflect.DeepEqual(got.Repositories, want) {
		t.Fatalf("paths: %+v", got)
	}
	got = runJSON(t, false, "list", "--archived", "--full-path", "--json")
	if !reflect.DeepEqual(got.Repositories, []map[string]any{{"path": filepath.Join(w, ".archive/team/old")}}) {
		t.Fatal(got)
	}
}

func TestJSONGetRejectsCredentials(t *testing.T) {
	w := gitWorkspace(t)
	for _, arg := range []string{
		"test-secret@github.com/example/project",
		"user:test-secret@git.example.org/team/project@latest",
		"https://test-secret@github.com/example/project@main",
		"//test-secret@git.example.org/team/project",
		"test-secret%2Fvalue@git.example.org/team/project",
		"https://example.org/team/project?token=test-secret",
	} {
		t.Run(arg, func(t *testing.T) {
			got := runJSON(t, true, "get", "--json", arg)
			if len(got.Repositories) != 0 || len(got.Errors) != 1 || got.Errors[0].Code != "invalid_repository" || got.Errors[0].Path != "" {
				t.Fatalf("unexpected credential error: %+v", got)
			}
		})
	}
	if entries, err := os.ReadDir(w); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected workspace changes: %v, %v", entries, err)
	}
}

func TestGetLiteralRef(t *testing.T) {
	gitWorkspace(t)
	const name = "github.com/example/project"
	remote := localRemote(t, "https://"+name+".git")
	const ref = "progress-50%"
	git(t, remote, "branch", ref)
	git(t, remote, "branch", "topic/build")
	commit := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "commit", "--allow-empty", "-m", "advance")
	got := runJSON(t, false, "get", "--json", name+"@"+ref)
	want := []map[string]any{{"path": name, "action": "cloned", "requested_ref": ref, "resolved_ref": ref, "commit": commit}}
	if !reflect.DeepEqual(got.Repositories, want) {
		t.Fatalf("unexpected checkout: %+v", got)
	}
	const another = "topic/build@25%"
	git(t, remote, "branch", another)
	got = runJSON(t, false, "get", "--json", "--update", "https://"+name+".git@"+another)
	if row := got.Repositories[0]; row["requested_ref"] != another || row["resolved_ref"] != another || row["commit"] != git(t, remote, "rev-parse", "HEAD") {
		t.Fatalf("unexpected update: %+v", got)
	}

	// Text mode must check out the same branch even when the prefix exists.
	workspace := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", workspace)
	if err := newRootCommand([]string{"get", name + "@" + another}).Execute(); err != nil {
		t.Fatal(err)
	}
	if branch := git(t, filepath.Join(workspace, name), "branch", "--show-current"); branch != another {
		t.Errorf("text checkout = %q, want %q", branch, another)
	}
}

func TestJSONGet(t *testing.T) {
	gitWorkspace(t)
	const name = "github.com/example/project"
	remote := localRemote(t, "https://"+name+".git")
	git(t, remote, "tag", "-a", "v1.2.3", "-m", "release")
	commit := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "commit", "--allow-empty", "-m", "advance")
	got := runJSON(t, true, "get", "--json", "https://user:test-secret@example.org/team/repo.git",
		"github.com/example/missing", name+"@latest", name+"@trunk")
	want := []map[string]any{
		{"path": name, "action": "cloned", "requested_ref": "latest", "resolved_ref": "v1.2.3", "commit": commit},
		{"path": name, "action": "skipped", "requested_ref": "trunk"},
	}
	if !reflect.DeepEqual(got.Repositories, want) || len(got.Errors) != 2 || got.Errors[0].Code != "invalid_repository" ||
		got.Errors[1].Path != "github.com/example/missing" || got.Errors[1].Code != "get_failed" {
		t.Fatalf("unexpected get result: %+v", got)
	}
	got = runJSON(t, false, "get", name+"@latest", "--update", "--json")
	want[0]["action"] = "updated"
	if !reflect.DeepEqual(got.Repositories, want[:1]) {
		t.Fatalf("unchanged release: %+v", got)
	}
}

func TestJSONGetDefaultAndUpdate(t *testing.T) {
	gitWorkspace(t)
	const name = "github.com/example/project"
	remote := localRemote(t, "https://"+name+".git")
	for _, action := range []string{"cloned", "updated"} {
		git(t, remote, "commit", "--allow-empty", "-m", action)
		got := runJSON(t, false, "get", "--update", name, "--json")
		want := []map[string]any{{"path": name, "action": action, "resolved_ref": "trunk", "commit": git(t, remote, "rev-parse", "HEAD")}}
		if !reflect.DeepEqual(got.Repositories, want) {
			t.Fatalf("unexpected get result: %+v", got)
		}
	}
	git(t, remote, "tag", "v1", "HEAD~1")
	got := runJSON(t, false, "get", "--json", "--update", name+"@v1")
	if row := got.Repositories[0]; row["resolved_ref"] != "v1" || row["commit"] != git(t, remote, "rev-parse", "v1") {
		t.Fatalf("detached checkout: %+v", got)
	}
}

func TestJSONSyncSetupFailure(t *testing.T) {
	got := runJSONWithProviders(t, nil, true, "sync", "unknown.invalid/test-secret", "--json")
	if got.Status != "incomplete" || got.Errors[0].Code != "sync_failed" || got.Summary["total"] != 0 || len(got.Repositories) != 0 {
		t.Fatal(got)
	}
}

func TestJSONSyncTidyAfterFailure(t *testing.T) {
	w := gitWorkspace(t)
	old, current := testRemoteRepo("old"), testRemoteRepo("current")
	git(t, w, "init", old.name.localPathAbsolute())
	const loose = "git.example.org/team/notes"
	writeFile(t, filepath.Join(w, loose), "keep")
	provider := newWorkspaceProvider(current, testRemoteRepo("missing"))
	provider.renamed = map[string]remoteRepo{old.name.path: current}
	got := runJSONWithProviders(t, repoProviders{provider}, true, "sync", "--json", "--tidy", "--no-update", "git.example.org/team")
	want := []jsonMove{{"moved", old.name.String(), current.name.String()}}
	if !reflect.DeepEqual(got.Moves, want) || got.Status != "incomplete" || got.Summary["failed"] != 1 {
		t.Fatal(got)
	}
	checkFile(t, filepath.Join(w, loose), "keep")
}

func TestJSONSyncPartialResults(t *testing.T) {
	w := gitWorkspace(t)
	project, broken, archived := testRemoteRepo("z"), testRemoteRepo("b"), testRemoteRepo("a")
	localRemote(t, project.cloneURL)
	archived.isArchived = true
	writeFile(t, filepath.Join(archived.name.localPathAbsolute(), "notes"), "keep")
	provider := newWorkspaceProvider(project, broken, archived)
	provider.listErr = errors.New("test-secret")
	got := runJSONWithProviders(t, repoProviders{provider}, true, "sync", "git.example.org/team", "--json", "--log-level", "debug")
	want := []map[string]any{
		{"path": archived.name.String(), "action": "archived"},
		{"path": broken.name.String(), "action": "failed"},
		{"path": project.name.String(), "action": "cloned"},
	}
	summary := map[string]int{"total": 3, "cloned": 1, "failed": 1, "archived": 1, "skipped": 0, "updated": 0, "unfinished": 0}
	if got.Status != "incomplete" || !reflect.DeepEqual(got.Repositories, want) || !reflect.DeepEqual(got.Summary, summary) ||
		len(got.Errors) != 2 || got.Errors[0].Code != "discovery_failed" || got.Errors[1].Code != "repository_failed" || got.Errors[1].Path != broken.name.String() {
		t.Fatalf("unexpected sync: %+v", got)
	}
	checkFile(t, filepath.Join(w, archiveDir, archived.name.String(), "notes"), "keep")
	provider.listErr = nil
	got = runJSONWithProviders(t, repoProviders{provider}, false, "sync", "--json", "--no-clone", "git.example.org/team")
	if got.Status != "complete" || got.Summary["total"] != 2 || got.Summary["updated"] != 1 || got.Summary["skipped"] != 1 {
		t.Fatal(got)
	}
}

func TestJSONSyncTidy(t *testing.T) {
	w := gitWorkspace(t)
	old, current := testRemoteRepo("old"), testRemoteRepo("current")
	git(t, w, "init", old.name.localPathAbsolute())
	const loose = "git.example.org/team/file"
	writeFile(t, filepath.Join(w, loose), "keep")
	provider := newWorkspaceProvider(current)
	provider.renamed = map[string]remoteRepo{old.name.path: current}
	provider.lookupErr = errors.New("test-secret")
	args := []string{"sync", "--json", "--tidy", "--no-update", "git.example.org/team"}
	got := runJSONWithProviders(t, repoProviders{provider}, true, args...)
	if len(got.Moves) != 0 || got.Errors[0].Code != "tidy_failed" {
		t.Fatal(got)
	}
	provider.lookupErr = nil
	got = runJSONWithProviders(t, repoProviders{provider}, false, args...)
	want := []jsonMove{{"moved", old.name.String(), current.name.String()}, {"trashed", loose, ".trash/" + loose}}
	if !reflect.DeepEqual(got.Moves, want) || got.Summary["skipped"] != 1 {
		t.Fatal(got)
	}
	checkFile(t, filepath.Join(w, trashDir, loose), "keep")
}

func TestJSONSyncMultipleWorkerBatches(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	const n = 2*syncWorkerPoolSize + 1
	var repos []remoteRepo
	for i := n - 1; i >= 0; i-- {
		repos = append(repos, testRemoteRepo(fmt.Sprintf("%04d", i)))
	}
	provider := newWorkspaceProvider(repos...)
	got := runJSONWithProviders(t, repoProviders{provider}, false, "sync", "--no-clone", "--json", "git.example.org/team")
	if len(got.Repositories) != n || got.Summary["skipped"] != n || got.Summary["total"] != n {
		t.Fatal(got)
	}
	for i, row := range got.Repositories {
		if row["action"] != "skipped" || row["path"] != repos[n-1-i].name.String() {
			t.Fatalf("row %d: %v", i, row)
		}
	}
}

func TestJSONSyncUnfinished(t *testing.T) {
	report := newJSONReport()
	report.finishSync(t.TempDir(), syncStats{total: 1}, context.Canceled)
	if report.Status != "cancelled" || report.Summary.Unfinished != 1 || report.Summary.Failed != 0 ||
		len(report.Errors) != 1 || report.Errors[0].Code != "cancelled" {
		t.Fatal(report)
	}
}
