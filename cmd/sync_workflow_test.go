package cmd

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mtibben/orgit/syncprinter"
)

type workspaceProvider struct {
	genericRepoProvider
	repos   []RemoteRepo
	listErr error
	renamed map[string]RemoteRepo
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
	previous := KnownGitProviders
	t.Cleanup(func() { KnownGitProviders = previous })
	KnownGitProviders = []RepoProvider{provider}
	return provider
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
	for _, want := range []string{"Listing repositories from git.example.org/team", "cloned " + dir, "1 archived", "done"} {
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

func TestSyncArchiveConflictPreservesBothCopies(t *testing.T) {
	workspace := gitWorkspace(t)
	repo := remoteRepo("old")
	repo.IsArchived = true
	useWorkspaceProvider(t, repo)
	source := filepath.Join(repo.RepoName.LocalPathAbsolute(), "notes")
	destination := filepath.Join(workspace, ".archive", repo.RepoName.String(), "notes")
	writeFile(t, source, "local")
	writeFile(t, destination, "previous archive")
	err := doSync(context.Background(), "git.example.org/team", false, false, true, false, NewProgressLogger("quiet"))
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected archive conflict, got %v", err)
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
	for _, want := range []string{"index.lock", "error cloning", "2 errors", "incomplete"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
	checkFile(t, lock, "busy")
	checkAbsent(t, missing.RepoName.LocalPathAbsolute())
	checkFile(t, filepath.Join(workspace, ".archive", archived.RepoName.String(), "notes"), "keep")
}
