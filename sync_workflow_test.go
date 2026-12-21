package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v57/github"
)

type workspaceProvider struct {
	genericRepoProvider
	repos     []remoteRepo
	listErr   error
	lookupErr error
	renamed   map[string]remoteRepo
}

func (p *workspaceProvider) listRepos(ctx context.Context, org string, includeArchived bool, repos chan remoteRepo) error {
	for _, repo := range p.repos {
		if !includeArchived && repo.isArchived {
			continue
		}
		select {
		case repos <- repo:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return p.listErr
}

func (p *workspaceProvider) getRepo(ctx context.Context, path string) (remoteRepo, error) {
	if p.lookupErr != nil {
		return remoteRepo{}, p.lookupErr
	}
	if repo, ok := p.renamed[path]; ok {
		return repo, nil
	}
	return remoteRepo{}, errRepoNotFound
}

func newWorkspaceProvider(repos ...remoteRepo) *workspaceProvider {
	return &workspaceProvider{
		genericRepoProvider: genericRepoProvider{prefix: "git.example.org/"},
		repos:               repos,
	}
}

func testRemoteRepo(name string) remoteRepo {
	repo := repoName{host: "git.example.org", path: "team/" + name}
	return remoteRepo{name: repo, cloneURL: repo.gitURL(), defaultBranch: "trunk"}
}

func testSyncTarget(name string) syncTarget {
	repo := testRemoteRepo(name)
	return syncTarget{remoteRepo: repo, gitURL: mustParseGitRepo(repo.cloneURL)}
}

func isGitRepo(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && info.IsDir()
}

func TestSyncWorkspace(t *testing.T) {
	workspace := gitWorkspace(t)
	project := testRemoteRepo("project")
	remote := localRemote(t, project.cloneURL)
	archived := testRemoteRepo("archived")
	archived.isArchived = true
	absent := testRemoteRepo("never-cloned")
	absent.isArchived = true
	ignored := testRemoteRepo("ignored")
	provider := newWorkspaceProvider(project, archived, absent, ignored)
	writeFile(t, filepath.Join(workspace, ".orgitignore"), ignored.name.String()+"\n")
	writeFile(t, filepath.Join(archived.name.localPathAbsolute(), "notes"), "keep")

	var output bytes.Buffer
	logger := newProgressLogger("verbose")
	logger.printer = newSyncPrinter(&output)
	if err := doSync(context.Background(), repoProviders{provider}, "https://git.example.org/team", true, true, true, false, logger); err != nil {
		t.Fatal(err)
	}
	dir := project.name.localPathAbsolute()
	checkFile(t, filepath.Join(dir, "tracked"), "original")
	checkFile(t, filepath.Join(workspace, ".archive", archived.name.String(), "notes"), "keep")
	checkAbsent(t, archived.name.localPathAbsolute())
	checkAbsent(t, absent.name.localPathAbsolute())
	checkAbsent(t, ignored.name.localPathAbsolute())
	for _, want := range []string{"Listing repositories from git.example.org/team", "cloned " + dir, "Sync complete: 2 repositories\n  1 cloned\n  1 archived\n"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q in %q", want, output.String())
		}
	}

	writeFile(t, filepath.Join(remote, "tracked"), "updated")
	git(t, remote, "commit", "-am", "new version")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, false, false, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "original")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, true, false, false, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "updated")
}

func TestSyncSummaryWithDisabledOperations(t *testing.T) {
	for _, tc := range []struct {
		name          string
		clone, update bool
		want          string
	}{
		{"no clone", false, true, "  1 updated\n  1 skipped\n"},
		{"no update", true, false, "  1 cloned\n  1 skipped\n"},
		{"both disabled", false, false, "  2 skipped\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitWorkspace(t)
			existing, missing := testRemoteRepo("existing"), testRemoteRepo("missing")
			provider := newWorkspaceProvider(existing, missing)
			localRemote(t, existing.cloneURL)
			localRemote(t, missing.cloneURL)
			if err := getProject(t, mustParseGitRepo(existing.cloneURL), false); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			logger := newProgressLogger("info")
			logger.printer = newSyncPrinter(&out)
			if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", tc.clone, tc.update, false, false, logger); err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(out.String(), "Sync complete: 2 repositories\n"+tc.want) {
				t.Errorf("unexpected summary: %q", out.String())
			}
			if strings.Contains(out.String(), "Syncing repos... 0/0") {
				t.Errorf("empty progress fraction: %q", out.String())
			}
		})
	}
}

func TestSyncSummaryWithoutWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listErr error
		want    string
	}{
		{"empty", nil, "Sync complete: 0 repositories\n"},
		{"listing failed", errors.New("listing failed"), "Sync incomplete: 0 repositories\n"},
		{"cancelled", context.Canceled, "Sync cancelled: 0 repositories\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORGIT_WORKSPACE", t.TempDir())
			provider := newWorkspaceProvider()
			provider.listErr = tc.listErr
			var out bytes.Buffer
			logger := newProgressLogger("info")
			logger.printer = newSyncPrinter(&out)
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, true, logger)
			if !errors.Is(err, tc.listErr) || !strings.HasSuffix(out.String(), tc.want) {
				t.Errorf("unexpected result: %v, output %q", err, out.String())
			}
		})
	}
}

func TestCancelledWorkerIsUnfinished(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	workers := newSyncReposWorkerPool(ctx, testSyncWorkspace(t), true, true, true, logger)
	cancel()
	workers.submit(testSyncTarget("pending"))
	if err := workers.wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	logger.endProgressLine("cancelled")
	if !strings.HasSuffix(out.String(), "Sync cancelled: 1 repository\n  1 unfinished\n") {
		t.Errorf("unexpected cancellation summary: %q", out.String())
	}
}

func TestSyncAbsentArchiveNeverCountsAsWork(t *testing.T) {
	for _, tidy := range []bool{false, true} {
		t.Run(fmt.Sprintf("tidy=%t", tidy), func(t *testing.T) {
			t.Setenv("ORGIT_WORKSPACE", t.TempDir())
			absent := testRemoteRepo("absent")
			absent.isArchived = true
			provider := newWorkspaceProvider(absent)
			var out bytes.Buffer
			logger := newProgressLogger("info")
			logger.printer = newSyncPrinter(&out)
			if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, tidy, logger); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "Syncing repos...") || !strings.HasSuffix(out.String(), "Sync complete: 0 repositories\n") {
				t.Errorf("absent archive appeared in progress: %q", out.String())
			}
		})
	}
}

func TestCancelledSyncExcludesAbsentArchive(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	workers := newSyncReposWorkerPool(ctx, testSyncWorkspace(t), true, true, true, logger)
	absent := testSyncTarget("absent")
	absent.isArchived = true
	cancel()
	workers.submit(absent)
	if err := workers.wait(); err != nil {
		t.Errorf("unexpected work for absent archive: %v", err)
	}
	logger.endProgressLine("cancelled")
	if got := out.String(); got != "Sync cancelled: 0 repositories\n" {
		t.Errorf("unexpected cancellation summary: %q", got)
	}
}

func TestCancelledTidyCountsWorkBeyondPoolLimit(t *testing.T) {
	w := gitWorkspace(t)
	const count = syncWorkerPoolSize + 3
	provider := newWorkspaceProvider()
	for i := range count {
		provider.repos = append(provider.repos, testRemoteRepo(fmt.Sprintf("project-%d", i)))
	}
	absent := testRemoteRepo("absent")
	absent.isArchived = true
	provider.repos = append(provider.repos, absent, testRemoteRepo("ignored"))
	writeFile(t, filepath.Join(w, ".orgitignore"), "git.example.org/team/ignored\n")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	// Hold each worker before it starts Git. Cancel when the pool fills,
	// leaving more repositories in the plan than can have been submitted.
	var started atomic.Int32
	logger.writerFor = func(string) io.Writer {
		if started.Add(1) == syncWorkerPoolSize {
			cancel()
		}
		<-ctx.Done()
		return io.Discard
	}
	err := doSync(ctx, repoProviders{provider}, "git.example.org/team", true, true, true, true, logger)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	want := fmt.Sprintf("Sync cancelled: %d repositories\n  %d unfinished\n", count, count)
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("expected %q, got %q", want, out.String())
	}
}

func TestTidyCountsArchiveAfterRename(t *testing.T) {
	w := gitWorkspace(t)
	current := testRemoteRepo("current")
	current.isArchived = true
	provider := newWorkspaceProvider(current)
	provider.renamed = map[string]remoteRepo{"team/old": current}
	old := testRemoteRepo("old").name.localPathAbsolute()
	git(t, w, "init", old)
	writeFile(t, filepath.Join(old, "notes"), "keep")
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, true, logger); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(w, ".archive", current.name.String(), "notes"), "keep")
	if !strings.HasSuffix(out.String(), "Sync complete: 1 repository\n  1 archived\n") {
		t.Errorf("unexpected summary after rename: %q", out.String())
	}
}

func TestSyncSummarySkipsEmptyRepository(t *testing.T) {
	w := gitWorkspace(t)
	repo := testRemoteRepo("empty")
	provider := newWorkspaceProvider(repo)
	remote := t.TempDir()
	git(t, remote, "init", "--bare")
	git(t, w, "config", "--global", "url."+remote+".insteadOf", repo.cloneURL)
	url := mustParseGitRepo(repo.cloneURL)
	if err := getProject(t, url, false); err != nil {
		t.Fatal(err)
	}
	if err := getProject(t, url, true); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, false, false, logger); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "Sync complete: 1 repository\n  1 skipped\n") {
		t.Errorf("unexpected summary: %q", out.String())
	}
}

func TestSyncArchiveConflictPreservesBothCopies(t *testing.T) {
	workspace := gitWorkspace(t)
	repo := testRemoteRepo("old")
	repo.isArchived = true
	provider := newWorkspaceProvider(repo)
	source := filepath.Join(repo.name.localPathAbsolute(), "notes")
	destination := filepath.Join(workspace, ".archive", repo.name.String(), "notes")
	writeFile(t, source, "local")
	writeFile(t, destination, "previous archive")
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, true, false, logger)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected archive conflict, got %v", err)
	}
	if !strings.HasSuffix(out.String(), "Sync incomplete: 1 repository\n  1 failed\n") {
		t.Errorf("unexpected archive failure summary: %q", out.String())
	}
	checkFile(t, source, "local")
	checkFile(t, destination, "previous archive")
}

func TestSyncTidy(t *testing.T) {
	workspace := gitWorkspace(t)
	team := filepath.Join(workspace, "git.example.org", "team")
	provider := newWorkspaceProvider(testRemoteRepo("group/current"))
	provider.renamed = map[string]remoteRepo{"team/old-name": testRemoteRepo("new-name")}
	for _, repo := range []string{"group/current", "old-name", "removed"} {
		git(t, workspace, "init", filepath.Join(team, repo))
		writeFile(t, filepath.Join(team, repo, "notes"), repo)
	}
	writeFile(t, filepath.Join(team, "loose.txt"), "loose file")
	writeFile(t, filepath.Join(team, "extra", "file"), "extra file")

	err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, false, true, newProgressLogger("quiet"))
	if err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(team, "group/current/notes"), "group/current")
	checkFile(t, filepath.Join(team, "new-name/notes"), "old-name")
	checkAbsent(t, filepath.Join(team, "old-name"))
	trash := filepath.Join(workspace, ".trash/git.example.org/team")
	checkFile(t, filepath.Join(trash, "removed/notes"), "removed")
	checkFile(t, filepath.Join(trash, "loose.txt"), "loose file")
	checkFile(t, filepath.Join(trash, "extra/file"), "extra file")
}

func TestTidyProtectsEarlierRenameDestination(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	team := filepath.Join(w, "git.example.org/team")
	// The walk sees this entire subtree before it discovers the rename.
	writeFile(t, filepath.Join(team, "a/obsolete/.git/HEAD"), "obsolete")
	writeFile(t, filepath.Join(team, "z/old/.git/HEAD"), "local")
	provider := newWorkspaceProvider(testRemoteRepo("current"))
	provider.renamed = map[string]remoteRepo{"team/z/old": testRemoteRepo("a/new")}
	logger := newProgressLogger("quiet")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, false, true, logger); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(team, "a/new/.git/HEAD"), "local")
	checkAbsent(t, filepath.Join(team, "z/old"))
	checkAbsent(t, filepath.Join(team, "a/obsolete"))
	checkFile(t, filepath.Join(w, trashDir, "git.example.org/team/a/obsolete/.git/HEAD"), "obsolete")
}

func TestTidyGitHubLookups(t *testing.T) {
	w := gitWorkspace(t)
	localRemote(t, "https://github.com/team/current.git")
	gh := newGithubRepoProvider()
	gh.client = github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/orgs/team":
			return apiResponse(http.StatusOK, "{}"), nil
		case "/orgs/team/repos":
			return apiResponse(http.StatusOK, `[{"clone_url":"https://github.com/team/current.git"}]`), nil
		case "/repos/team/removed":
			return apiResponse(http.StatusNotFound, "{}"), nil
		case "/repos/team/transferred":
			return apiResponse(http.StatusOK, `{"clone_url":"https://github.com/other/transferred.git"}`), nil
		default:
			t.Errorf("unexpected lookup %s", r.URL.Path)
			return apiResponse(http.StatusOK, `{"clone_url":"https://github.com/vendor/lib.git"}`), nil
		}
	})}).WithAuthToken("test-token")
	team := filepath.Join(w, "github.com/team")
	for _, name := range []string{"removed", "transferred", "vendor/lib"} {
		git(t, w, "init", filepath.Join(team, name))
		writeFile(t, filepath.Join(team, name, "notes"), name)
	}

	if err := doSync(context.Background(), repoProviders{gh}, "github.com/team", true, false, false, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(team, "current/tracked"), "original")
	checkAbsent(t, filepath.Join(team, "removed"))
	checkFile(t, filepath.Join(w, ".trash/github.com/team/removed/notes"), "removed")
	checkAbsent(t, filepath.Join(team, "transferred"))
	checkFile(t, filepath.Join(w, "github.com/other/transferred/notes"), "transferred")
	checkFile(t, filepath.Join(team, "vendor/lib/notes"), "vendor/lib")
	checkAbsent(t, filepath.Join(w, "github.com/vendor"))
}

func TestTidyPreservesPrivateCheckoutOnAnonymousGitHubLookup(t *testing.T) {
	w := gitWorkspace(t)
	localRemote(t, "https://github.com/team/public.git")
	gh := newGithubRepoProvider()
	gh.client = github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/orgs/team":
			return apiResponse(http.StatusOK, "{}"), nil
		case "/orgs/team/repos":
			return apiResponse(http.StatusOK, `[{"clone_url":"https://github.com/team/public.git"}]`), nil
		case "/repos/team/private":
			return apiResponse(http.StatusNotFound, "{}"), nil
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			return apiResponse(http.StatusBadRequest, "{}"), nil
		}
	})})
	team := filepath.Join(w, "github.com/team")
	private := filepath.Join(team, "private")
	git(t, w, "init", private)
	writeFile(t, filepath.Join(private, "notes"), "local changes")
	writeFile(t, filepath.Join(team, "loose"), "loose file")
	if err := doSync(context.Background(), repoProviders{gh}, "github.com/team", true, false, false, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(private, "notes"), "local changes")
	checkAbsent(t, filepath.Join(w, ".trash/github.com/team/private"))
	checkFile(t, filepath.Join(team, "public/tracked"), "original")
	checkFile(t, filepath.Join(w, ".trash/github.com/team/loose"), "loose file")
}

func TestTidyCaseOnlyRename(t *testing.T) {
	w := gitWorkspace(t)
	old, current := testRemoteRepo("project"), testRemoteRepo("Project")
	provider := newWorkspaceProvider(current)
	provider.renamed = map[string]remoteRepo{old.name.path: current}
	src, dst := old.name.localPathAbsolute(), current.name.localPathAbsolute()
	git(t, w, "init", src)
	writeFile(t, filepath.Join(src, "notes"), "local changes")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, false, false, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	// Stat of either spelling succeeds on a case-insensitive volume.
	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "Project" {
		t.Errorf("expected only Project, got %v", entries)
	}
	checkFile(t, filepath.Join(dst, "notes"), "local changes")
	checkAbsent(t, filepath.Join(w, ".trash"))
}

func TestTidyCaseOnlyRenameRequiresSameDirectory(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	move := workspaceMove{from: "team/project", to: "team/Project"}
	src := filepath.Join(w, move.from)
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	// Exercise both filesystem behaviors regardless of the host's case rules.
	for _, dir := range []string{src, t.TempDir()} {
		dst, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := move.isCaseOnlyRename(w, dst), dir == src; got != want {
			t.Errorf("isCaseOnlyRename(%s) = %v, want %v", dir, got, want)
		}
	}
}

func TestSyncProtectsMainCheckoutWithLinkedWorktrees(t *testing.T) {
	for _, kind := range []string{"rename", "trash", "archive"} {
		t.Run(kind, func(t *testing.T) {
			w := gitWorkspace(t)
			old, current := testRemoteRepo("former/old"), testRemoteRepo("current")
			localRemote(t, current.cloneURL)
			provider := newWorkspaceProvider(current)
			switch kind {
			case "rename":
				provider.renamed = map[string]remoteRepo{old.name.path: current}
			case "archive":
				old.isArchived = true
				provider.repos = append(provider.repos, old)
			}
			src := old.name.localPathAbsolute()
			git(t, w, "init", src)
			git(t, src, "commit", "--allow-empty", "-m", "initial")
			linked := filepath.Join(t.TempDir(), "linked")
			git(t, src, "worktree", "add", "--detach", linked)
			head := git(t, linked, "rev-parse", "HEAD")

			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, false, true, true, newProgressLogger("quiet"))
			if err == nil || !strings.Contains(err.Error(), "linked worktree") {
				t.Fatalf("expected worktree conflict, got %v", err)
			}
			if kind == "rename" {
				checkAbsent(t, current.name.localPathAbsolute())
			}
			checkAbsent(t, filepath.Join(w, ".trash"))
			checkAbsent(t, filepath.Join(w, ".archive"))
			if got := git(t, linked, "rev-parse", "HEAD"); got != head {
				t.Errorf("linked HEAD = %q, want %q", got, head)
			}
		})
	}
}

func TestSyncChildGlobDoesNotIgnoreParentRepos(t *testing.T) {
	w := gitWorkspace(t)
	current, nested := testRemoteRepo("current"), testRemoteRepo("sub/project")
	localRemote(t, current.cloneURL)
	provider := newWorkspaceProvider(current, nested, testRemoteRepo("excluded"))
	writeFile(t, filepath.Join(w, ".orgitignore"), "git.example.org/team/*/*\nexcluded/\n")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, false, false, false, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	team := filepath.Join(w, "git.example.org/team")
	checkFile(t, filepath.Join(team, "current/tracked"), "original")
	checkAbsent(t, nested.name.localPathAbsolute())
	checkAbsent(t, filepath.Join(team, "excluded"))

	provider.renamed = map[string]remoteRepo{"team/old": testRemoteRepo("new")}
	for _, name := range []string{"old", "sub/project", "excluded", "removed"} {
		git(t, w, "init", filepath.Join(team, name))
	}
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, false, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"new", "sub/project", "excluded"} {
		if !isGitRepo(filepath.Join(team, name)) {
			t.Errorf("missing checkout %s", name)
		}
	}
	checkAbsent(t, filepath.Join(team, "old"))
	checkAbsent(t, filepath.Join(team, "removed"))
	if !isGitRepo(filepath.Join(w, ".trash/git.example.org/team/removed")) {
		t.Error("missing removed checkout in trash")
	}
}

func TestSyncSkipsTidyAfterIncompleteListing(t *testing.T) {
	for _, cause := range []error{errors.New("page unavailable"), context.Canceled} {
		t.Run(cause.Error(), func(t *testing.T) {
			workspace := gitWorkspace(t)
			notes := filepath.Join(workspace, "git.example.org/team/local/notes")
			writeFile(t, notes, "keep")
			provider := newWorkspaceProvider(testRemoteRepo("first"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if errors.Is(cause, context.Canceled) {
				cancel()
			} else {
				provider.listErr = cause
			}
			err := doSync(ctx, repoProviders{provider}, "git.example.org/team", false, false, false, true, newProgressLogger("quiet"))
			if !errors.Is(err, cause) {
				t.Fatalf("got %v, want %v", err, cause)
			}
			checkFile(t, notes, "keep")
			checkAbsent(t, filepath.Join(workspace, ".trash"))
		})
	}
}

func TestSyncReportsFailedJobsAndFinishesOtherWork(t *testing.T) {
	workspace := gitWorkspace(t)
	locked := testRemoteRepo("locked")
	archived := testRemoteRepo("old")
	archived.isArchived = true
	missing := testRemoteRepo("missing")
	provider := newWorkspaceProvider(locked, archived, missing)
	lock := filepath.Join(locked.name.localPathAbsolute(), ".git/index.lock")
	writeFile(t, lock, "busy")
	writeFile(t, filepath.Join(archived.name.localPathAbsolute(), "notes"), "keep")

	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	err := runUntilInterrupted(context.Background(), logger, func(ctx context.Context) error {
		// The missing repository has no local URL rewrite. Git rejects HTTPS
		// before trying the network because only file transport is enabled.
		return doSync(ctx, repoProviders{provider}, "git.example.org/team", true, true, true, false, logger)
	})
	if err == nil {
		t.Fatal("sync succeeded despite a locked index and failed clone")
	}
	for _, want := range []string{"index.lock", "error cloning", "Sync incomplete: 3 repositories\n  1 archived\n  2 failed\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
	checkFile(t, lock, "busy")
	checkAbsent(t, missing.name.localPathAbsolute())
	checkFile(t, filepath.Join(workspace, ".archive", archived.name.String(), "notes"), "keep")
}

func TestTidyReusesCheckoutBeforeCloning(t *testing.T) {
	workspace := gitWorkspace(t)
	old := testRemoteRepo("former/old")
	current := testRemoteRepo("group/current")
	remote := localRemote(t, current.cloneURL)
	git(t, remote, "config", "--global", "--add", "url."+remote+".insteadOf", old.cloneURL)
	if err := getProject(t, mustParseGitRepo(old.cloneURL), false); err != nil {
		t.Fatal(err)
	}
	src, dst := old.name.localPathAbsolute(), current.name.localPathAbsolute()
	git(t, src, "branch", "local-only")
	writeFile(t, filepath.Join(src, "notes"), "local notes")
	provider := newWorkspaceProvider(current)
	provider.renamed = map[string]remoteRepo{old.name.path: current}

	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkAbsent(t, src)
	if got := git(t, dst, "branch", "--list", "local-only"); got != "local-only" {
		t.Errorf("missing local branch after rename: %q", got)
	}
	if got := git(t, dst, "config", "remote.origin.url"); got != current.cloneURL {
		t.Errorf("origin = %q, want %q", got, current.cloneURL)
	}
	if got := git(t, dst, "show", "stash^3:notes"); got != "local notes" {
		t.Errorf("lost local stash: %q", got)
	}
	checkAbsent(t, filepath.Join(workspace, ".trash", old.name.String()))
}

func TestTidySkipsEmptyListings(t *testing.T) {
	for _, kind := range []string{"empty", "all ignored", "outside group"} {
		t.Run(kind, func(t *testing.T) {
			w := gitWorkspace(t)
			provider := newWorkspaceProvider()
			switch kind {
			case "all ignored":
				provider.repos = []remoteRepo{testRemoteRepo("ignored")}
				writeFile(t, filepath.Join(w, ".orgitignore"), "git.example.org/team/ignored\n")
			case "outside group":
				provider.repos = []remoteRepo{testRemoteRepo("elsewhere")}
				provider.repos[0].name.path = "other/repo"
				provider.repos[0].cloneURL = provider.repos[0].name.gitURL()
			}
			notes := filepath.Join(w, "git.example.org/team/local/notes")
			writeFile(t, notes, "keep")
			var out bytes.Buffer
			logger := newProgressLogger("info")
			logger.printer = newSyncPrinter(&out)
			if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, true, true, logger); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "Skipping tidy") {
				t.Errorf("missing explanation in %q", out.String())
			}
			checkFile(t, notes, "keep")
			checkAbsent(t, filepath.Join(w, ".trash"))
		})
	}
}

func TestTidyConflictsPreserveBothCopies(t *testing.T) {
	for _, kind := range []string{"rename", "trash"} {
		t.Run(kind, func(t *testing.T) {
			w := gitWorkspace(t)
			current := testRemoteRepo("current")
			provider := newWorkspaceProvider(current)
			src := filepath.Join(w, "git.example.org/team/old")
			dest := filepath.Join(w, ".trash/git.example.org/team/old")
			if kind == "rename" {
				provider.renamed = map[string]remoteRepo{"team/old": current}
				git(t, w, "init", src)
				src = filepath.Join(src, "notes")
				dest = filepath.Join(current.name.localPathAbsolute(), "notes")
			}
			earlier := filepath.Join(w, "git.example.org/team/a-first")
			writeFile(t, earlier, "also keep")
			writeFile(t, src, "original")
			writeFile(t, dest, "existing")
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, true, true, newProgressLogger("quiet"))
			if err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("expected conflict, got %v", err)
			}
			checkFile(t, earlier, "also keep")
			checkFile(t, src, "original")
			checkFile(t, dest, "existing")
		})
	}
}

func TestTidyFirstSyncAndIgnoredPaths(t *testing.T) {
	w := gitWorkspace(t)
	project := testRemoteRepo("project")
	localRemote(t, project.cloneURL)
	ignored := testRemoteRepo("local/ignored")
	provider := newWorkspaceProvider(project, ignored)
	writeFile(t, filepath.Join(w, ".orgitignore"), ignored.name.String()+"/\n")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(project.name.localPathAbsolute(), "tracked"), "original")
	checkAbsent(t, ignored.name.localPathAbsolute())

	team := filepath.Join(w, "git.example.org/team")
	git(t, w, "init", ignored.name.localPathAbsolute())
	writeFile(t, filepath.Join(team, "local/ignored/notes"), "keep")
	writeFile(t, filepath.Join(team, "local/worktree/.git"), "gitdir: elsewhere")
	writeFile(t, filepath.Join(team, "local/extra"), "loose")
	if err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, false, true, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(team, "local/ignored/notes"), "keep")
	checkFile(t, filepath.Join(team, "local/worktree/.git"), "gitdir: elsewhere")
	checkFile(t, filepath.Join(w, ".trash/git.example.org/team/local/extra"), "loose")
}

func TestTidySkipsTrashOnFailure(t *testing.T) {
	for _, stage := range []string{"lookup", "clone", "update"} {
		t.Run(stage, func(t *testing.T) {
			w := gitWorkspace(t)
			current := testRemoteRepo("current")
			provider := newWorkspaceProvider(current)
			team := filepath.Join(w, "git.example.org/team")
			writeFile(t, filepath.Join(team, "a-loose-file"), "keep")
			git(t, w, "init", filepath.Join(team, "old"))
			switch stage {
			case "lookup":
				provider.lookupErr = errors.New("permission denied")
			case "update":
				writeFile(t, filepath.Join(team, "current/.git/index.lock"), "busy")
			}
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, true, newProgressLogger("quiet"))
			if err == nil {
				t.Fatal("expected sync error")
			}
			if stage == "lookup" && !errors.Is(err, provider.lookupErr) {
				t.Fatalf("lost lookup error: %v", err)
			}
			checkFile(t, filepath.Join(team, "a-loose-file"), "keep")
			if !isGitRepo(filepath.Join(team, "old")) {
				t.Error("original repository was moved")
			}
			checkAbsent(t, filepath.Join(w, ".trash"))
		})
	}
}

func TestTidyRejectsSymlinkedPaths(t *testing.T) {
	for _, name := range []string{"git.example.org", ".trash", "git.example.org/team/new"} {
		t.Run(name, func(t *testing.T) {
			w := gitWorkspace(t)
			outside := t.TempDir()
			provider := newWorkspaceProvider(testRemoteRepo("new/current"))
			link := filepath.Join(w, name)
			if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			notes := filepath.Join(w, "git.example.org/team/notes")
			writeFile(t, notes, "keep")
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, true, true, newProgressLogger("quiet"))
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("expected symlink error, got %v", err)
			}
			checkFile(t, notes, "keep")
			checkAbsent(t, filepath.Join(outside, "git.example.org"))
		})
	}
}

func TestTidyRejectsRenameIntoCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, source, parent string
		worktree             bool
	}{
		{"parent moves later", "a", "z", false},
		{"parent moves first", "z", "a", false},
		{"linked worktree", "a", "z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := t.TempDir()
			t.Setenv("ORGIT_WORKSPACE", w)
			source, parent := testRemoteRepo(tc.source), testRemoteRepo(tc.parent)
			current := testRemoteRepo("new")
			// --no-archive excludes this destination from discovery. Only
			// the lookup of the old name reveals the nested destination.
			target := testRemoteRepo(tc.parent + "/subgroup/project")
			target.isArchived = true
			provider := newWorkspaceProvider(current, target)
			provider.renamed = map[string]remoteRepo{
				source.name.path: target,
				parent.name.path: current,
			}
			src, dst := source.name.localPathAbsolute(), parent.name.localPathAbsolute()
			writeFile(t, filepath.Join(src, ".git", "HEAD"), "source")
			marker := filepath.Join(dst, ".git", "HEAD")
			if tc.worktree {
				marker = filepath.Join(dst, ".git")
			}
			writeFile(t, marker, "parent")
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, false, true, newProgressLogger("quiet"))
			if err == nil || !strings.Contains(err.Error(), "existing repository") {
				t.Fatalf("expected a checkout conflict, got %v", err)
			}
			checkFile(t, filepath.Join(src, ".git", "HEAD"), "source")
			checkFile(t, marker, "parent")
			checkAbsent(t, filepath.Join(dst, "subgroup"))
			checkAbsent(t, current.name.localPathAbsolute())
			checkAbsent(t, filepath.Join(w, trashDir))
		})
	}
}

func TestTidyChecksDestinationAncestorsBeforeMoving(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	ctx := context.Background()
	move := workspaceMove{from: "example.org/team/source", to: "example.org/team/group/project"}
	parent := workspaceMove{from: "example.org/team/other", to: "example.org/team/group"}
	plan := tidyPlan{renames: []workspaceMove{move, parent}}
	if err := plan.validate(ctx, w); err == nil || !strings.Contains(err.Error(), "planned checkout") {
		t.Fatalf("expected overlapping renames to fail, got %v", err)
	}

	// An ordinary subgroup is fine until it becomes a checkout.
	plan.renames = []workspaceMove{move}
	src := filepath.Join(w, move.from, ".git", "HEAD")
	writeFile(t, src, "source")
	writeFile(t, filepath.Join(w, parent.to, "notes"), "keep")
	if err := plan.validate(ctx, w); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w, parent.to, ".git", "HEAD"), "parent")
	if err := applyMoves(ctx, w, plan.renames, newProgressLogger("quiet")); err == nil {
		t.Fatal("accepted a checkout created after validation")
	}
	checkFile(t, src, "source")
	checkAbsent(t, filepath.Join(w, move.to))
}

func TestTidyRejectsAmbiguousRename(t *testing.T) {
	w := gitWorkspace(t)
	current := testRemoteRepo("new")
	provider := newWorkspaceProvider(current)
	provider.renamed = map[string]remoteRepo{"team/first": current, "team/second": current}
	for old := range provider.renamed {
		git(t, w, "init", filepath.Join(w, "git.example.org", old))
	}
	err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", true, true, true, true, newProgressLogger("quiet"))
	if err == nil || !strings.Contains(err.Error(), "cannot move both") {
		t.Fatalf("expected a rename conflict, got %v", err)
	}
	for old := range provider.renamed {
		if !isGitRepo(filepath.Join(w, "git.example.org", old)) {
			t.Errorf("original checkout %s moved", old)
		}
	}
	checkAbsent(t, current.name.localPathAbsolute())
}

func TestTidyRechecksPlannedMoves(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	move := workspaceMove{from: "example.org/team/notes", to: ".trash/example.org/team/notes"}
	plan := tidyPlan{trash: []workspaceMove{move}}
	src, dst := filepath.Join(w, move.from), filepath.Join(w, move.to)
	writeFile(t, src, "original")
	if err := plan.validate(context.Background(), w); err != nil {
		t.Fatal(err)
	}

	logger := newProgressLogger("quiet")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := applyMoves(ctx, w, plan.trash, logger); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	checkAbsent(t, dst)
	writeFile(t, dst, "created during sync")
	if err := applyMoves(context.Background(), w, plan.trash, logger); err == nil {
		t.Fatal("expected a destination conflict")
	}
	checkFile(t, src, "original")
	checkFile(t, dst, "created during sync")
}

func TestSyncInvalidCloneURL(t *testing.T) {
	for _, tc := range []struct {
		name, url      string
		tidy, archived bool
	}{
		{"streaming", "https://git.example.org/team/bad%zz.git", false, false},
		{"archived", "https://git.example.org/team/bad%zz.git", false, true},
		{"missing host", "/team/project.git", true, false},
		{"missing project", "https://git.example.org/.git", true, false},
		{"parent path", "https://git.example.org/team/%2e%2e/project.git", true, false},
		{"empty", "", true, true},
		{"tidy", "https://git.example.org/team/bad%zz.git", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := gitWorkspace(t)
			bad := testRemoteRepo("broken")
			bad.cloneURL, bad.isArchived = tc.url, tc.archived
			provider := newWorkspaceProvider(bad, testRemoteRepo("valid"))
			notes := filepath.Join(w, "git.example.org/team/notes")
			writeFile(t, notes, "keep")
			logger := newProgressLogger("quiet")
			err := doSync(context.Background(), repoProviders{provider}, "git.example.org/team", false, false, true, tc.tidy, logger)
			if err == nil || !strings.Contains(err.Error(), "clone URL") {
				t.Fatalf("expected invalid clone URL, got %v", err)
			}
			if tc.tidy && logger.stats.total != 0 {
				t.Fatalf("started tidy with an incomplete listing: %+v", logger.stats)
			}
			if !tc.tidy && logger.stats.skipped != 1 {
				t.Fatalf("lost the valid repository after a bad URL: %+v", logger.stats)
			}
			checkFile(t, notes, "keep")
		})
	}
}
