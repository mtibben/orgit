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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gitlab "github.com/xanzy/go-gitlab"
)

func TestProviderClientLifetime(t *testing.T) {
	authHome(t)
	t.Setenv("GH_TOKEN", "test-token")
	t.Setenv("GITLAB_HOST", "git.example.org")
	t.Setenv("GITLAB_TOKEN", "test-token")
	t.Setenv("GITLAB_HOSTS", "git.example.org")
	providers := newRepoProviders()
	resolve := func(name string, logger *progressLogger) repoProvider {
		t.Helper()
		p, err := providers.resolve(context.Background(), name, logger.debug)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	text := newSyncLogger("debug", false)
	json := newSyncLogger("debug", true)
	gh := resolve("github.com/team", text).(githubRepoProvider)
	nextGH := resolve("github.com/team", json).(githubRepoProvider)
	first := gh.client
	if err := gh.initClient(context.Background()); err != nil || first == nil || first != gh.client || first == nextGH.client {
		t.Fatal("expected one GitHub client per sync")
	}

	gl := resolve("git.example.org/team", text).(gitlabRepoProvider)
	client := gl.client
	err := gl.initClient(context.Background())
	nextGL := resolve("git.example.org/team", json).(gitlabRepoProvider)
	if !gl.debug || nextGL.debug {
		t.Fatal("GitLab debug logging must be enabled only for text mode")
	}
	if !gl.authenticated || !nextGL.authenticated {
		t.Fatal("expected both GitLab clients to use the configured token")
	}
	if err != nil || gl.client == nil || client != gl.client || client == nextGL.client {
		t.Fatalf("expected one GitLab client per sync, got error %v", err)
	}
}

// Hold the first batch until all slots are occupied, then enforce the
// concurrency limit on every call without relying on elapsed time.
type requestGate struct {
	limit           int32
	active, started atomic.Int32
	ready           chan struct{}
}

func (g *requestGate) enter(ctx context.Context) error {
	if n := g.active.Add(1); n > g.limit {
		return fmt.Errorf("too many concurrent requests: %d", n)
	}
	if g.started.Add(1) == g.limit {
		close(g.ready)
	}
	select {
	case <-g.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type gatedProvider struct {
	*workspaceProvider
	gate *requestGate
}

func (p gatedProvider) listRepos(ctx context.Context, org string, archive bool, repos chan remoteRepo) error {
	defer p.gate.active.Add(-1)
	if err := p.gate.enter(ctx); err != nil {
		return err
	}
	return p.workspaceProvider.listRepos(ctx, org, archive, repos)
}

func TestConcurrentSyncCommands(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gate := &requestGate{limit: 2, ready: make(chan struct{})}
	// Both commands must reach discovery before either can return.
	failing := newWorkspaceProvider()
	failing.listErr = errors.New("text discovery failed")
	text := newRootCommandWithProviders([]string{"sync", "--log-level", "quiet", "git.example.org/team"},
		repoProviders{gatedProvider{failing, gate}})
	project := testRemoteRepo("json")
	jsonCmd := newRootCommandWithProviders([]string{"sync", "--json", "--log-level", "debug", "--no-clone", "git.example.org/team"},
		repoProviders{gatedProvider{newWorkspaceProvider(project), gate}})
	var textOut, textErr, jsonOut, jsonErr bytes.Buffer
	text.SetOut(&textOut)
	text.SetErr(&textErr)
	jsonCmd.SetOut(&jsonOut)
	jsonCmd.SetErr(&jsonErr)

	done := make(chan error, 1)
	go func() { done <- text.ExecuteContext(ctx) }()
	err := jsonCmd.ExecuteContext(ctx)
	textResult := <-done
	if !errors.Is(textResult, failing.listErr) || textOut.Len() != 0 || !strings.Contains(textErr.String(), failing.listErr.Error()) {
		t.Fatalf("text sync: %v, stdout %q, stderr %q", textResult, textOut.String(), textErr.String())
	}
	if err != nil || jsonErr.Len() != 0 {
		t.Fatalf("JSON sync: %v, stderr %q", err, jsonErr.String())
	}
	got := decodeOutput(t, jsonOut.Bytes())
	if got.Status != "complete" || len(got.Repositories) != 1 || got.Repositories[0]["path"] != project.name.String() {
		t.Fatalf("unexpected JSON sync result: %+v", got)
	}
}

type streamingProvider struct {
	workspaceProvider
	started <-chan struct{}
}

func (p *streamingProvider) listRepos(ctx context.Context, org string, archive bool, repos chan remoteRepo) error {
	if err := p.workspaceProvider.listRepos(ctx, org, archive, repos); err != nil {
		return err
	}
	// Discovery cannot finish until both repositories are being processed.
	select {
	case <-p.started:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestSyncStreamsBeforeDiscoveryFinishes(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gate := requestGate{limit: 2, ready: make(chan struct{})}
	p := &streamingProvider{started: gate.ready}
	p.prefix = "git.example.org/"
	p.repos = []remoteRepo{testRemoteRepo("first"), testRemoteRepo("second")}
	logger := newProgressLogger("quiet")
	logger.writerFor = func(string) io.Writer {
		defer gate.active.Add(-1)
		if err := gate.enter(ctx); err != nil {
			t.Error(err)
		}
		return io.Discard
	}
	if err := doSync(ctx, repoProviders{p}, "git.example.org/team", false, false, false, false, logger); err != nil {
		t.Fatal(err)
	}
	if logger.stats != (syncStats{total: 2, skipped: 2}) {
		t.Fatalf("sync returned before workers completed: %+v", logger.stats)
	}
}

func TestGitlabConcurrentPagination(t *testing.T) {
	gl := newGitlabRepoProvider("git.example.org")
	gl.authenticated = true
	for name, list := range map[string]func(context.Context, *gitlab.Client, string, bool, chan remoteRepo) error{
		"group": gl.listReposByOrg, "user": gl.listReposByUser,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			const pages = 6
			gate := requestGate{limit: 3, ready: make(chan struct{})}
			later := make(chan struct{}, 2)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer test-token" || r.URL.Query().Get("min_access_level") != "30" {
					return nil, errors.New("missing authentication or Developer access filter")
				}
				page, err := strconv.Atoi(r.URL.Query().Get("page"))
				if err != nil || page < 1 || page > pages {
					return nil, fmt.Errorf("unexpected page %d", page)
				}
				defer gate.active.Add(-1)
				if err := gate.enter(r.Context()); err != nil {
					return nil, err
				}
				// Complete both later requests before releasing page 1.
				switch page {
				case 1:
					for range 2 {
						select {
						case <-later:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
				case 2, 3:
					defer func() { later <- struct{}{} }()
				}
				resp := apiResponse(http.StatusOK, fmt.Sprintf(`[{"web_url":"https://git.example.org/team/p%d"}]`, page))
				resp.Header.Set("X-Total-Pages", strconv.Itoa(pages))
				resp.Header.Set("RateLimit-Limit", "6000")
				if page < pages {
					resp.Header.Set("X-Next-Page", strconv.Itoa(page+1))
				}
				return resp, nil
			})
			client, err := newGitlabClient("test-token", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			repos := make(chan remoteRepo, pages)
			if err := list(ctx, client, "team", true, repos); err != nil {
				t.Fatal(err)
			}
			close(repos)
			var got []string
			for repo := range repos {
				got = append(got, repo.name.path)
			}
			if strings.Join(got, ",") != "team/p1,team/p2,team/p3,team/p4,team/p5,team/p6" {
				t.Fatalf("unexpected repository order %v", got)
			}
		})
	}
}

func TestGitlabPageFailureCancelsEarlierRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	failure := errors.New("failed to list projects")
	err := listGitlabProjects(ctx, make(chan remoteRepo), func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
		switch page {
		case 1:
			return nil, &gitlab.Response{NextPage: 2, TotalPages: 3}, nil
		case 2:
			close(started)
			<-ctx.Done()
			close(stopped)
			return nil, nil, ctx.Err()
		default:
			select {
			case <-started:
				return nil, nil, failure
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
	})
	if !errors.Is(err, failure) {
		t.Fatalf("lost page failure: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("listing returned before the pending request stopped")
	}
}

func TestGitlabIncompletePagination(t *testing.T) {
	for _, next := range []int{0, 1, 3} {
		err := listGitlabProjects(context.Background(), make(chan remoteRepo), func(_ context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
			if page != 1 {
				return nil, &gitlab.Response{}, nil
			}
			return nil, &gitlab.Response{NextPage: next, TotalPages: 3}, nil
		})
		if err == nil {
			t.Errorf("accepted incomplete listing with next page %d", next)
		}
	}
}

type lookupProvider struct {
	workspaceProvider
	lookup func(context.Context, string) (remoteRepo, error)
}

func (p *lookupProvider) getRepo(ctx context.Context, path string) (remoteRepo, error) {
	return p.lookup(ctx, path)
}

func TestTidyConcurrentLookups(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	var want []workspaceMove
	for i := range 20 {
		old, newName := testRemoteRepo(fmt.Sprintf("old-%02d", i)), testRemoteRepo(fmt.Sprintf("new-%02d", i))
		if err := os.MkdirAll(filepath.Join(old.name.localPathAbsolute(), ".git"), 0755); err != nil {
			t.Fatal(err)
		}
		want = append(want, workspaceMove{old.name.String(), newName.name.String()})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gate := requestGate{limit: 8, ready: make(chan struct{})}
	p := &lookupProvider{lookup: func(ctx context.Context, name string) (remoteRepo, error) {
		defer gate.active.Add(-1)
		if err := gate.enter(ctx); err != nil {
			return remoteRepo{}, err
		}
		return testRemoteRepo("new-" + strings.TrimPrefix(name, "team/old-")), nil
	}}
	plan, err := planTidy(ctx, mustParseRepoName("git.example.org/team"), []syncTarget{testSyncTarget("current")}, p, testSyncWorkspace(t), newProgressLogger("quiet"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.renames, want) || len(plan.trash) != 0 {
		t.Fatalf("unexpected move plan: %+v", plan)
	}
}

func TestTidyLookupFailureCancelsPendingWork(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	for _, name := range []string{"old", "pending", "unavailable"} {
		writeFile(t, filepath.Join(testRemoteRepo(name).name.localPathAbsolute(), ".git", "HEAD"), "local")
	}
	loose := filepath.Join(w, "git.example.org/team/notes")
	writeFile(t, loose, "keep")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	failure := errors.New("lookup failed")
	p := &lookupProvider{lookup: func(ctx context.Context, name string) (remoteRepo, error) {
		switch name {
		case "team/old":
			return testRemoteRepo("new"), nil
		case "team/pending":
			close(started)
			<-ctx.Done()
			close(stopped)
			return remoteRepo{}, ctx.Err()
		default:
			select {
			case <-started:
				return remoteRepo{}, failure
			case <-ctx.Done():
				return remoteRepo{}, ctx.Err()
			}
		}
	}}
	p.prefix = "git.example.org/"
	p.repos = []remoteRepo{testRemoteRepo("new")}
	if err := doSync(ctx, repoProviders{p}, "git.example.org/team", false, false, false, true, newProgressLogger("quiet")); !errors.Is(err, failure) {
		t.Fatalf("lost lookup failure: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("sync returned with a lookup still running")
	}
	checkFile(t, loose, "keep")
	checkFile(t, filepath.Join(testRemoteRepo("old").name.localPathAbsolute(), ".git", "HEAD"), "local")
	checkAbsent(t, testRemoteRepo("new").name.localPathAbsolute())
	checkAbsent(t, filepath.Join(w, trashDir))
}
