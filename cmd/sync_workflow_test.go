package cmd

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
	"github.com/mtibben/orgit/syncprinter"
)

type workspaceProvider struct {
	genericRepoProvider
	repos     []RemoteRepo
	listErr   error
	lookupErr error
	renamed   map[string]RemoteRepo
}

func (p *workspaceProvider) ListRepos(ctx context.Context, org string, includeArchived bool, repos chan RemoteRepo) error {
	for _, repo := range p.repos {
		if !includeArchived && repo.IsArchived {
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

func (p *workspaceProvider) GetRepo(ctx context.Context, path string) (RemoteRepo, error) {
	if p.lookupErr != nil {
		return RemoteRepo{}, p.lookupErr
	}
	if repo, ok := p.renamed[path]; ok {
		return repo, nil
	}
	return RemoteRepo{}, ErrRepoNotFound
}

func useWorkspaceProvider(t *testing.T, repos ...RemoteRepo) *workspaceProvider {
	t.Helper()
	provider := &workspaceProvider{
		genericRepoProvider: genericRepoProvider{prefix: "git.example.org/"},
		repos:               repos,
	}
	useProvider(t, provider)
	return provider
}

func useProvider(t *testing.T, provider RepoProvider) {
	t.Helper()
	previous := KnownGitProviders
	t.Cleanup(func() { KnownGitProviders = previous })
	KnownGitProviders = []RepoProvider{provider}
}

func remoteRepo(name string) RemoteRepo {
	repo := RepoName{Host: "git.example.org", Path: "team/" + name}
	return RemoteRepo{RepoName: repo, CloneUrl: repo.GitUrl(), DefaultBranch: "trunk"}
}

func TestSyncWorkspace(t *testing.T) {
	workspace := gitWorkspace(t)
	project := remoteRepo("project")
	remote := localRemote(t, project.CloneUrl)
	archived := remoteRepo("archived")
	archived.IsArchived = true
	absent := remoteRepo("never-cloned")
	absent.IsArchived = true
	ignored := remoteRepo("ignored")
	useWorkspaceProvider(t, project, archived, absent, ignored)
	writeFile(t, filepath.Join(workspace, ".orgitignore"), ignored.RepoName.String()+"\n")
	writeFile(t, filepath.Join(archived.RepoName.LocalPathAbsolute(), "notes"), "keep")

	var output bytes.Buffer
	logger := NewProgressLogger("verbose")
	logger.Printer = syncprinter.NewPrinter(&output)
	if err := doSync(context.Background(), "https://git.example.org/team", true, true, true, false, logger); err != nil {
		t.Fatal(err)
	}
	dir := project.RepoName.LocalPathAbsolute()
	checkFile(t, filepath.Join(dir, "tracked"), "original")
	checkFile(t, filepath.Join(workspace, ".archive", archived.RepoName.String(), "notes"), "keep")
	checkAbsent(t, archived.RepoName.LocalPathAbsolute())
	checkAbsent(t, absent.RepoName.LocalPathAbsolute())
	checkAbsent(t, ignored.RepoName.LocalPathAbsolute())
	for _, want := range []string{"Listing repositories from git.example.org/team", "cloned " + dir, "Sync complete: 2 repositories\n  1 cloned\n  1 archived\n"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q in %q", want, output.String())
		}
	}

	writeFile(t, filepath.Join(remote, "tracked"), "updated")
	git(t, remote, "commit", "-am", "new version")
	if err := doSync(context.Background(), "git.example.org/team", false, false, false, false, NewProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(dir, "tracked"), "original")
	if err := doSync(context.Background(), "git.example.org/team", false, true, false, false, NewProgressLogger("quiet")); err != nil {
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
			existing, missing := remoteRepo("existing"), remoteRepo("missing")
			useWorkspaceProvider(t, existing, missing)
			localRemote(t, existing.CloneUrl)
			localRemote(t, missing.CloneUrl)
			if err := getProject(t, mustParseGitRepo(existing.CloneUrl), false); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			logger := NewProgressLogger("info")
			logger.Printer = syncprinter.NewPrinter(&out)
			if err := doSync(context.Background(), "git.example.org/team", tc.clone, tc.update, false, false, logger); err != nil {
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
			provider := useWorkspaceProvider(t)
			provider.listErr = tc.listErr
			var out bytes.Buffer
			logger := NewProgressLogger("info")
			logger.Printer = syncprinter.NewPrinter(&out)
			err := doSync(context.Background(), "git.example.org/team", true, true, true, true, logger)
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
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	workers := NewSyncReposWorkerPool(ctx, true, true, true, logger)
	cancel()
	workers.submit(remoteRepo("pending"))
	if err := workers.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	logger.EndProgressLine("cancelled")
	if !strings.HasSuffix(out.String(), "Sync cancelled: 1 repository\n  1 unfinished\n") {
		t.Errorf("unexpected cancellation summary: %q", out.String())
	}
}

func TestSyncAbsentArchiveNeverCountsAsWork(t *testing.T) {
	for _, tidy := range []bool{false, true} {
		t.Run(fmt.Sprintf("tidy=%t", tidy), func(t *testing.T) {
			t.Setenv("ORGIT_WORKSPACE", t.TempDir())
			absent := remoteRepo("absent")
			absent.IsArchived = true
			useWorkspaceProvider(t, absent)
			var out bytes.Buffer
			logger := NewProgressLogger("info")
			logger.Printer = syncprinter.NewPrinter(&out)
			if err := doSync(context.Background(), "git.example.org/team", true, true, true, tidy, logger); err != nil {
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
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	workers := NewSyncReposWorkerPool(ctx, true, true, true, logger)
	absent := remoteRepo("absent")
	absent.IsArchived = true
	cancel()
	workers.submit(absent)
	if err := workers.Wait(); err != nil {
		t.Errorf("unexpected work for absent archive: %v", err)
	}
	logger.EndProgressLine("cancelled")
	if got := out.String(); got != "Sync cancelled: 0 repositories\n" {
		t.Errorf("unexpected cancellation summary: %q", got)
	}
}

func TestCancelledTidyCountsWorkBeyondPoolLimit(t *testing.T) {
	w := gitWorkspace(t)
	const count = SyncWorkerPoolSize + 3
	provider := useWorkspaceProvider(t)
	for i := range count {
		provider.repos = append(provider.repos, remoteRepo(fmt.Sprintf("project-%d", i)))
	}
	absent := remoteRepo("absent")
	absent.IsArchived = true
	provider.repos = append(provider.repos, absent, remoteRepo("ignored"))
	writeFile(t, filepath.Join(w, ".orgitignore"), "git.example.org/team/ignored\n")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	// Hold each worker before it starts Git. Cancel when the pool fills,
	// leaving more repositories in the plan than can have been submitted.
	var started atomic.Int32
	logger.WriterFor = func(string) io.Writer {
		if started.Add(1) == SyncWorkerPoolSize {
			cancel()
		}
		<-ctx.Done()
		return io.Discard
	}
	err := doSync(ctx, "git.example.org/team", true, true, true, true, logger)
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
	current := remoteRepo("current")
	current.IsArchived = true
	provider := useWorkspaceProvider(t, current)
	provider.renamed = map[string]RemoteRepo{"team/old": current}
	old := remoteRepo("old").RepoName.LocalPathAbsolute()
	git(t, w, "init", old)
	writeFile(t, filepath.Join(old, "notes"), "keep")
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	if err := doSync(context.Background(), "git.example.org/team", true, true, true, true, logger); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(w, ".archive", current.RepoName.String(), "notes"), "keep")
	if !strings.HasSuffix(out.String(), "Sync complete: 1 repository\n  1 archived\n") {
		t.Errorf("unexpected summary after rename: %q", out.String())
	}
}

func TestSyncSummarySkipsEmptyRepository(t *testing.T) {
	w := gitWorkspace(t)
	repo := remoteRepo("empty")
	useWorkspaceProvider(t, repo)
	remote := t.TempDir()
	git(t, remote, "init", "--bare")
	git(t, w, "config", "--global", "url."+remote+".insteadOf", repo.CloneUrl)
	url := mustParseGitRepo(repo.CloneUrl)
	if err := getProject(t, url, false); err != nil {
		t.Fatal(err)
	}
	if err := getProject(t, url, true); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	if err := doSync(context.Background(), "git.example.org/team", true, true, false, false, logger); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "Sync complete: 1 repository\n  1 skipped\n") {
		t.Errorf("unexpected summary: %q", out.String())
	}
}

func TestSyncArchiveConflictPreservesBothCopies(t *testing.T) {
	workspace := gitWorkspace(t)
	repo := remoteRepo("old")
	repo.IsArchived = true
	useWorkspaceProvider(t, repo)
	source := filepath.Join(repo.RepoName.LocalPathAbsolute(), "notes")
	destination := filepath.Join(workspace, ".archive", repo.RepoName.String(), "notes")
	writeFile(t, source, "local")
	writeFile(t, destination, "previous archive")
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	err := doSync(context.Background(), "git.example.org/team", false, false, true, false, logger)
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
	provider := useWorkspaceProvider(t, remoteRepo("group/current"))
	provider.renamed = map[string]RemoteRepo{"team/old-name": remoteRepo("new-name")}
	for _, repo := range []string{"group/current", "old-name", "removed"} {
		git(t, workspace, "init", filepath.Join(team, repo))
		writeFile(t, filepath.Join(team, repo, "notes"), repo)
	}
	writeFile(t, filepath.Join(team, "loose.txt"), "loose file")
	writeFile(t, filepath.Join(team, "extra", "file"), "extra file")

	err := doSync(context.Background(), "git.example.org/team", false, false, false, true, NewProgressLogger("quiet"))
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

func TestTidyGitHubLookups(t *testing.T) {
	w := gitWorkspace(t)
	localRemote(t, "https://github.com/team/current.git")
	gh := NewGithubRepoProvider()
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
	useProvider(t, gh)
	team := filepath.Join(w, "github.com/team")
	for _, name := range []string{"removed", "transferred", "vendor/lib"} {
		git(t, w, "init", filepath.Join(team, name))
		writeFile(t, filepath.Join(team, name, "notes"), name)
	}

	if err := doSync(context.Background(), "github.com/team", true, false, false, true, NewProgressLogger("quiet")); err != nil {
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
	gh := NewGithubRepoProvider()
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
	useProvider(t, gh)
	team := filepath.Join(w, "github.com/team")
	private := filepath.Join(team, "private")
	git(t, w, "init", private)
	writeFile(t, filepath.Join(private, "notes"), "local changes")
	writeFile(t, filepath.Join(team, "loose"), "loose file")
	if err := doSync(context.Background(), "github.com/team", true, false, false, true, NewProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(private, "notes"), "local changes")
	checkAbsent(t, filepath.Join(w, ".trash/github.com/team/private"))
	checkFile(t, filepath.Join(team, "public/tracked"), "original")
	checkFile(t, filepath.Join(w, ".trash/github.com/team/loose"), "loose file")
}

func TestTidyCaseOnlyRename(t *testing.T) {
	w := gitWorkspace(t)
	old, current := remoteRepo("project"), remoteRepo("Project")
	provider := useWorkspaceProvider(t, current)
	provider.renamed = map[string]RemoteRepo{old.RepoName.Path: current}
	src, dst := old.RepoName.LocalPathAbsolute(), current.RepoName.LocalPathAbsolute()
	git(t, w, "init", src)
	writeFile(t, filepath.Join(src, "notes"), "local changes")
	if err := doSync(context.Background(), "git.example.org/team", true, false, false, true, NewProgressLogger("quiet")); err != nil {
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
		if got, want := move.isCaseOnlyRename(dst), dir == src; got != want {
			t.Errorf("isCaseOnlyRename(%s) = %v, want %v", dir, got, want)
		}
	}
}

func TestSyncProtectsMainCheckoutWithLinkedWorktrees(t *testing.T) {
	for _, kind := range []string{"rename", "trash", "archive"} {
		t.Run(kind, func(t *testing.T) {
			w := gitWorkspace(t)
			old, current := remoteRepo("former/old"), remoteRepo("current")
			localRemote(t, current.CloneUrl)
			provider := useWorkspaceProvider(t, current)
			switch kind {
			case "rename":
				provider.renamed = map[string]RemoteRepo{old.RepoName.Path: current}
			case "archive":
				old.IsArchived = true
				provider.repos = append(provider.repos, old)
			}
			src := old.RepoName.LocalPathAbsolute()
			git(t, w, "init", src)
			git(t, src, "commit", "--allow-empty", "-m", "initial")
			linked := filepath.Join(t.TempDir(), "linked")
			git(t, src, "worktree", "add", "--detach", linked)
			head := git(t, linked, "rev-parse", "HEAD")

			err := doSync(context.Background(), "git.example.org/team", true, false, true, true, NewProgressLogger("quiet"))
			if err == nil || !strings.Contains(err.Error(), "linked worktree") {
				t.Fatalf("expected worktree conflict, got %v", err)
			}
			if kind == "rename" {
				checkAbsent(t, current.RepoName.LocalPathAbsolute())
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
	current, nested := remoteRepo("current"), remoteRepo("sub/project")
	localRemote(t, current.CloneUrl)
	provider := useWorkspaceProvider(t, current, nested, remoteRepo("excluded"))
	writeFile(t, filepath.Join(w, ".orgitignore"), "git.example.org/team/*/*\nexcluded/\n")
	if err := doSync(context.Background(), "git.example.org/team", true, false, false, false, NewProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	team := filepath.Join(w, "git.example.org/team")
	checkFile(t, filepath.Join(team, "current/tracked"), "original")
	checkAbsent(t, nested.RepoName.LocalPathAbsolute())
	checkAbsent(t, filepath.Join(team, "excluded"))

	provider.renamed = map[string]RemoteRepo{"team/old": remoteRepo("new")}
	for _, name := range []string{"old", "sub/project", "excluded", "removed"} {
		git(t, w, "init", filepath.Join(team, name))
	}
	if err := doSync(context.Background(), "git.example.org/team", false, false, false, true, NewProgressLogger("quiet")); err != nil {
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
			provider := useWorkspaceProvider(t, remoteRepo("first"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cause == context.Canceled {
				cancel()
			} else {
				provider.listErr = cause
			}
			err := doSync(ctx, "git.example.org/team", false, false, false, true, NewProgressLogger("quiet"))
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
	locked := remoteRepo("locked")
	archived := remoteRepo("old")
	archived.IsArchived = true
	missing := remoteRepo("missing")
	useWorkspaceProvider(t, locked, archived, missing)
	lock := filepath.Join(locked.RepoName.LocalPathAbsolute(), ".git/index.lock")
	writeFile(t, lock, "busy")
	writeFile(t, filepath.Join(archived.RepoName.LocalPathAbsolute(), "notes"), "keep")

	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	err := runUntilInterrupted(context.Background(), logger, func(ctx context.Context) error {
		// The missing repository has no local URL rewrite. Git rejects HTTPS
		// before trying the network because only file transport is enabled.
		return doSync(ctx, "git.example.org/team", true, true, true, false, logger)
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
	checkAbsent(t, missing.RepoName.LocalPathAbsolute())
	checkFile(t, filepath.Join(workspace, ".archive", archived.RepoName.String(), "notes"), "keep")
}

func TestTidyReusesCheckoutBeforeCloning(t *testing.T) {
	workspace := gitWorkspace(t)
	old := remoteRepo("former/old")
	current := remoteRepo("group/current")
	remote := localRemote(t, current.CloneUrl)
	git(t, remote, "config", "--global", "--add", "url."+remote+".insteadOf", old.CloneUrl)
	if err := getProject(t, mustParseGitRepo(old.CloneUrl), false); err != nil {
		t.Fatal(err)
	}
	src, dst := old.RepoName.LocalPathAbsolute(), current.RepoName.LocalPathAbsolute()
	git(t, src, "branch", "local-only")
	writeFile(t, filepath.Join(src, "notes"), "local notes")
	provider := useWorkspaceProvider(t, current)
	provider.renamed = map[string]RemoteRepo{old.RepoName.Path: current}

	if err := doSync(context.Background(), "git.example.org/team", true, true, true, true, NewProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkAbsent(t, src)
	if got := git(t, dst, "branch", "--list", "local-only"); got != "local-only" {
		t.Errorf("missing local branch after rename: %q", got)
	}
	if got := git(t, dst, "config", "remote.origin.url"); got != current.CloneUrl {
		t.Errorf("origin = %q, want %q", got, current.CloneUrl)
	}
	if got := git(t, dst, "show", "stash^3:notes"); got != "local notes" {
		t.Errorf("lost local stash: %q", got)
	}
	checkAbsent(t, filepath.Join(workspace, ".trash", old.RepoName.String()))
}

func TestTidySkipsEmptyListings(t *testing.T) {
	for _, kind := range []string{"empty", "all ignored", "outside group"} {
		t.Run(kind, func(t *testing.T) {
			w := gitWorkspace(t)
			provider := useWorkspaceProvider(t)
			switch kind {
			case "all ignored":
				provider.repos = []RemoteRepo{remoteRepo("ignored")}
				writeFile(t, filepath.Join(w, ".orgitignore"), "git.example.org/team/ignored\n")
			case "outside group":
				provider.repos = []RemoteRepo{remoteRepo("elsewhere")}
				provider.repos[0].RepoName.Path = "other/repo"
				provider.repos[0].CloneUrl = provider.repos[0].RepoName.GitUrl()
			}
			notes := filepath.Join(w, "git.example.org/team/local/notes")
			writeFile(t, notes, "keep")
			var out bytes.Buffer
			logger := NewProgressLogger("info")
			logger.Printer = syncprinter.NewPrinter(&out)
			if err := doSync(context.Background(), "git.example.org/team", false, false, true, true, logger); err != nil {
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
			current := remoteRepo("current")
			provider := useWorkspaceProvider(t, current)
			src := filepath.Join(w, "git.example.org/team/old")
			dest := filepath.Join(w, ".trash/git.example.org/team/old")
			if kind == "rename" {
				provider.renamed = map[string]RemoteRepo{"team/old": current}
				git(t, w, "init", src)
				src = filepath.Join(src, "notes")
				dest = filepath.Join(current.RepoName.LocalPathAbsolute(), "notes")
			}
			earlier := filepath.Join(w, "git.example.org/team/a-first")
			writeFile(t, earlier, "also keep")
			writeFile(t, src, "original")
			writeFile(t, dest, "existing")
			err := doSync(context.Background(), "git.example.org/team", false, false, true, true, NewProgressLogger("quiet"))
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
	project := remoteRepo("project")
	localRemote(t, project.CloneUrl)
	ignored := remoteRepo("local/ignored")
	useWorkspaceProvider(t, project, ignored)
	writeFile(t, filepath.Join(w, ".orgitignore"), ignored.RepoName.String()+"/\n")
	if err := doSync(context.Background(), "git.example.org/team", true, true, true, true, NewProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(project.RepoName.LocalPathAbsolute(), "tracked"), "original")
	checkAbsent(t, ignored.RepoName.LocalPathAbsolute())

	team := filepath.Join(w, "git.example.org/team")
	git(t, w, "init", ignored.RepoName.LocalPathAbsolute())
	writeFile(t, filepath.Join(team, "local/ignored/notes"), "keep")
	writeFile(t, filepath.Join(team, "local/worktree/.git"), "gitdir: elsewhere")
	writeFile(t, filepath.Join(team, "local/extra"), "loose")
	if err := doSync(context.Background(), "git.example.org/team", true, false, true, true, NewProgressLogger("quiet")); err != nil {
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
			current := remoteRepo("current")
			provider := useWorkspaceProvider(t, current)
			team := filepath.Join(w, "git.example.org/team")
			writeFile(t, filepath.Join(team, "a-loose-file"), "keep")
			git(t, w, "init", filepath.Join(team, "old"))
			switch stage {
			case "lookup":
				provider.lookupErr = errors.New("permission denied")
			case "update":
				writeFile(t, filepath.Join(team, "current/.git/index.lock"), "busy")
			}
			err := doSync(context.Background(), "git.example.org/team", true, true, true, true, NewProgressLogger("quiet"))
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
			useWorkspaceProvider(t, remoteRepo("new/current"))
			link := filepath.Join(w, name)
			if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			notes := filepath.Join(w, "git.example.org/team/notes")
			writeFile(t, notes, "keep")
			err := doSync(context.Background(), "git.example.org/team", false, false, true, true, NewProgressLogger("quiet"))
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
			source, parent := remoteRepo(tc.source), remoteRepo(tc.parent)
			current := remoteRepo("new")
			// --no-archive excludes this destination from discovery. Only
			// the lookup of the old name reveals the nested destination.
			target := remoteRepo(tc.parent + "/subgroup/project")
			target.IsArchived = true
			provider := useWorkspaceProvider(t, current, target)
			provider.renamed = map[string]RemoteRepo{
				source.RepoName.Path: target,
				parent.RepoName.Path: current,
			}
			src, dst := source.RepoName.LocalPathAbsolute(), parent.RepoName.LocalPathAbsolute()
			writeFile(t, filepath.Join(src, ".git", "HEAD"), "source")
			marker := filepath.Join(dst, ".git", "HEAD")
			if tc.worktree {
				marker = filepath.Join(dst, ".git")
			}
			writeFile(t, marker, "parent")
			err := doSync(context.Background(), "git.example.org/team", false, false, false, true, NewProgressLogger("quiet"))
			if err == nil || !strings.Contains(err.Error(), "existing repository") {
				t.Fatalf("expected a checkout conflict, got %v", err)
			}
			checkFile(t, filepath.Join(src, ".git", "HEAD"), "source")
			checkFile(t, marker, "parent")
			checkAbsent(t, filepath.Join(dst, "subgroup"))
			checkAbsent(t, current.RepoName.LocalPathAbsolute())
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
	if err := plan.validate(ctx); err == nil || !strings.Contains(err.Error(), "planned checkout") {
		t.Fatalf("expected overlapping renames to fail, got %v", err)
	}

	// An ordinary subgroup is fine until it becomes a checkout.
	plan.renames = []workspaceMove{move}
	src := filepath.Join(w, move.from, ".git", "HEAD")
	writeFile(t, src, "source")
	writeFile(t, filepath.Join(w, parent.to, "notes"), "keep")
	if err := plan.validate(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w, parent.to, ".git", "HEAD"), "parent")
	if err := applyMoves(ctx, plan.renames, NewProgressLogger("quiet")); err == nil {
		t.Fatal("accepted a checkout created after validation")
	}
	checkFile(t, src, "source")
	checkAbsent(t, filepath.Join(w, move.to))
}

func TestTidyRejectsAmbiguousRename(t *testing.T) {
	w := gitWorkspace(t)
	current := remoteRepo("new")
	provider := useWorkspaceProvider(t, current)
	provider.renamed = map[string]RemoteRepo{"team/first": current, "team/second": current}
	for old := range provider.renamed {
		git(t, w, "init", filepath.Join(w, "git.example.org", old))
	}
	err := doSync(context.Background(), "git.example.org/team", true, true, true, true, NewProgressLogger("quiet"))
	if err == nil || !strings.Contains(err.Error(), "cannot move both") {
		t.Fatalf("expected a rename conflict, got %v", err)
	}
	for old := range provider.renamed {
		if !isGitRepo(filepath.Join(w, "git.example.org", old)) {
			t.Errorf("original checkout %s moved", old)
		}
	}
	checkAbsent(t, current.RepoName.LocalPathAbsolute())
}

func TestTidyRechecksPlannedMoves(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	move := workspaceMove{from: "example.org/team/notes", to: ".trash/example.org/team/notes"}
	plan := tidyPlan{trash: []workspaceMove{move}}
	src, dst := filepath.Join(w, move.from), filepath.Join(w, move.to)
	writeFile(t, src, "original")
	if err := plan.validate(context.Background()); err != nil {
		t.Fatal(err)
	}

	logger := NewProgressLogger("quiet")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := applyMoves(ctx, plan.trash, logger); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	checkAbsent(t, dst)
	writeFile(t, dst, "created during sync")
	if err := applyMoves(context.Background(), plan.trash, logger); err == nil {
		t.Fatal("expected a destination conflict")
	}
	checkFile(t, src, "original")
	checkFile(t, dst, "created during sync")
}
