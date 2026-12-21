package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v57/github"
	gitlab "github.com/xanzy/go-gitlab"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := f(r)
	if resp != nil {
		resp.Request = r
	}
	return resp, err
}

func TestGitlabAPIHost(t *testing.T) {
	authHome(t)
	t.Setenv("GITLAB_HOST", "git.example.org")
	t.Setenv("GITLAB_TOKEN", "test-token")
	gl := newGitlabRepoProvider("git.example.org")
	if err := gl.initClient(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gl.authenticated {
		t.Fatal("expected a token for the configured GitLab host")
	}
	if got := gl.client.BaseURL().String(); got != "https://git.example.org/api/v4/" {
		t.Fatalf("unexpected API URL %s", got)
	}
}

func TestGitlabListingCancellation(t *testing.T) {
	gl := newGitlabRepoProvider("git.example.org")
	for name, list := range map[string]func(context.Context, *gitlab.Client, string, bool, chan remoteRepo) error{
		"group": gl.listReposByOrg, "user": gl.listReposByUser,
	} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{}, 3)
			var stopped atomic.Int32
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				started <- struct{}{}
				<-r.Context().Done()
				stopped.Add(1)
				return nil, r.Context().Err()
			})
			client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- list(ctx, client, "group", true, make(chan remoteRepo)) }()
			for range 3 {
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("expected three eager requests before the first response")
				}
			}
			cancel()
			select {
			case err := <-result:
				if stopped.Load() != 3 {
					t.Fatalf("only %d requests stopped before return", stopped.Load())
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("GitLab request ignored cancellation")
			}
		})
	}
}

func TestGitlabGroupPagination(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		page := r.URL.Query().Get("page")
		resp := apiResponse(http.StatusOK, `[{"web_url":"https://git.example.org/team/p`+page+`"}]`)
		resp.Header.Set("X-Total", "201")
		if page == "2" {
			resp.Header.Set("X-Total", "202") // skipped speculative result
		}
		if page == "1" {
			resp.Header.Set("X-Next-Page", "3")
		}
		return resp, nil
	})
	client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	gl := newGitlabRepoProvider("git.example.org")
	repos := make(chan remoteRepo, 5)
	if err := gl.listReposByOrg(context.Background(), client, "group", true, repos); err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || (<-repos).name.path != "team/p1" || (<-repos).name.path != "team/p3" {
		t.Error("expected only pages 1 and 3, in order")
	}
}

func apiResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestInvalidProviderURLs(t *testing.T) {
	fetch := func(github.ListOptions) ([]*github.Repository, *github.Response, error) {
		return []*github.Repository{{CloneURL: github.String("test-secret")}}, &github.Response{}, nil
	}
	repos := make(chan remoteRepo, 1)
	if err := listGithubPages(context.Background(), "org team", true, repos, fetch); err == nil || strings.Contains(err.Error(), "test-secret") || len(repos) != 0 {
		t.Fatalf("expected a safe GitHub error, got %v", err)
	}
	for _, project := range []*gitlab.Project{nil, {WebURL: "test-secret"}} {
		if _, err := gitlabRemoteRepo(project); err == nil || strings.Contains(err.Error(), "test-secret") {
			t.Fatalf("expected a safe GitLab error, got %v", err)
		}
	}
}

func TestGithubRepositoryDiscovery(t *testing.T) {
	const project = `{
		"url":"https://api.github.com/repos/team/project",
		"html_url":"https://github.com/team/project",
		"clone_url":"https://github.com/team/project.git",
		"default_branch":"trunk"
	}`
	want := remoteRepo{
		name:          repoName{host: "github.com", path: "team/project"},
		cloneURL:      "https://github.com/team/project.git",
		defaultBranch: "trunk",
	}
	for _, kind := range []string{"orgs", "users"} {
		t.Run(kind, func(t *testing.T) {
			gh := newGithubRepoProvider()
			gh.client = github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/orgs/team":
					if kind == "users" {
						return apiResponse(http.StatusNotFound, "{}"), nil
					}
					return apiResponse(http.StatusOK, "{}"), nil
				case "/" + kind + "/team/repos":
					switch r.URL.Query().Get("page") {
					case "", "1":
						resp := apiResponse(http.StatusOK, `[{"archived":true}]`)
						resp.Header.Set("Link", "<https://api.github.com"+r.URL.Path+`?page=2>; rel="next"`)
						return resp, nil
					case "2":
						return apiResponse(http.StatusOK, "["+project+"]"), nil
					}
				case "/repos/team/project":
					return apiResponse(http.StatusOK, project), nil
				}
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			})})
			repos := make(chan remoteRepo, 2)
			if err := gh.listRepos(context.Background(), "team", false, repos); err != nil {
				t.Fatal(err)
			}
			if len(repos) != 1 {
				t.Fatalf("got %d repositories, want one active project", len(repos))
			}
			if got := <-repos; got != want {
				t.Errorf("list returned %+v, want %+v", got, want)
			}
			got, err := gh.getRepo(context.Background(), "team/project")
			if err != nil || got != want {
				t.Errorf("lookup returned %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestGitHubPartialListing(t *testing.T) {
	for _, kind := range []string{"org", "user"} {
		t.Run(kind, func(t *testing.T) {
			repos := make(chan remoteRepo, 3)
			gh := newGithubRepoProvider()
			path := "/" + kind + "s/team/repos"
			requests := 0
			gh.client = github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if requests == 1 && r.URL.Path == "/orgs/team" {
					if kind == "user" {
						return apiResponse(http.StatusNotFound, "{}"), nil
					}
					return apiResponse(http.StatusOK, "{}"), nil
				}
				if r.URL.Path != path || r.URL.Query().Get("per_page") != "100" {
					t.Fatalf("unexpected listing request %s", r.URL)
				}
				switch requests {
				case 2:
					resp := apiResponse(http.StatusOK, `[
						{"clone_url":"https://github.com/team/old.git","archived":true},
						{"clone_url":"https://github.com/team/current.git"}
					]`)
					resp.Header.Set("Link", "<https://api.github.com"+path+`?page=4>; rel="next"`)
					return resp, nil
				case 3:
					if r.URL.Query().Get("page") != "4" || len(repos) != 2 {
						t.Fatalf("expected both results before following the next link, got %d before %s", len(repos), r.URL)
					}
					return apiResponse(http.StatusUnauthorized, `{"message":"test-secret"}`), nil
				default:
					t.Fatalf("unexpected extra request %s", r.URL)
					return nil, nil
				}
			})})
			err := gh.listRepos(context.Background(), "team", true, repos)
			if err == nil || !strings.Contains(err.Error(), kind+" team") || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("expected a sanitized second-page error for %s, got %v", kind, err)
			}
			if len(repos) != 2 {
				t.Fatalf("expected two results, got %d", len(repos))
			}
			first, second := <-repos, <-repos
			if first.name.path != "team/old" || !first.isArchived || second.name.path != "team/current" || second.isArchived {
				t.Fatalf("unexpected results: %+v, %+v", first, second)
			}
		})
	}
}

func TestGitHubCancelBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fetch := func(options github.ListOptions) ([]*github.Repository, *github.Response, error) {
		if options.Page == 2 {
			t.Fatal("requested another page after cancellation")
		}
		cancel()
		return nil, &github.Response{NextPage: 2}, nil
	}
	if err := listGithubPages(ctx, "user team", true, make(chan remoteRepo), fetch); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestGitHubCancelDuringDelivery(t *testing.T) {
	fetch := func(github.ListOptions) ([]*github.Repository, *github.Response, error) {
		return []*github.Repository{
			{CloneURL: github.String("https://github.com/team/first.git")},
			{CloneURL: github.String("https://github.com/team/second.git")},
		}, &github.Response{}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repos := make(chan remoteRepo)
	done := make(chan error, 1)
	go func() { done <- listGithubPages(ctx, "org team", true, repos, fetch) }()
	select {
	case <-repos:
		cancel() // No receiver for the second repository.
	case err := <-done:
		t.Fatalf("listing ended before delivery: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no repository delivered")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("delivery ignored cancellation")
	}
}

func TestGitHubLookupErrors(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			gh := newGithubRepoProvider()
			gh.client = github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return apiResponse(status, "{}"), nil
			})}).WithAuthToken("test-token")
			_, err := gh.getRepo(context.Background(), "team/project")
			if status == http.StatusNotFound {
				if !errors.Is(err, errRepoNotFound) {
					t.Errorf("want errRepoNotFound, got %v", err)
				}
				return
			}
			var apiErr *github.ErrorResponse
			if errors.Is(err, errRepoNotFound) || !errors.As(err, &apiErr) || apiErr.Response.StatusCode != status {
				t.Errorf("want original HTTP %d error, got %v", status, err)
			}
		})
	}
}

func TestGitlabUserFallbackAndLookup(t *testing.T) {
	const project = `{
		"web_url":"https://git.example.org/user/project",
		"http_url_to_repo":"https://git.example.org/user/project.git",
		"default_branch":"main"
	}`
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v4/groups/user/projects", "/api/v4/projects/user/missing":
			return apiResponse(http.StatusNotFound, "{}"), nil
		case "/api/v4/users/user/projects":
			if r.URL.Query().Get("archived") != "false" {
				t.Error("expected archived projects to be excluded")
			}
			return apiResponse(http.StatusOK, `[{"repository_access_level":"disabled"},`+project+"]"), nil
		case "/api/v4/projects/user/project":
			return apiResponse(http.StatusOK, project), nil
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}
	})
	gl := newGitlabRepoProvider("git.example.org")
	client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	gl.client = client
	repos := make(chan remoteRepo, 2)
	if err := gl.listRepos(context.Background(), "user", false, repos); err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 {
		t.Fatalf("got %d repositories, want one enabled project", len(repos))
	}
	want := remoteRepo{
		name:          repoName{host: "git.example.org", path: "user/project"},
		cloneURL:      "https://git.example.org/user/project.git",
		defaultBranch: "main",
	}
	if got := <-repos; got != want {
		t.Errorf("list returned %+v, want %+v", got, want)
	}
	got, err := gl.getRepo(context.Background(), "user/project")
	if err != nil || got != want {
		t.Errorf("lookup returned %+v, %v, want %+v", got, err, want)
	}
	if _, err := gl.getRepo(context.Background(), "user/missing"); !errors.Is(err, errRepoVisibilityUnknown) {
		t.Errorf("anonymous lookup returned %v, want unknown visibility", err)
	}
}

func TestGitlabPartialGroupListingFails(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v4/groups/team/projects" {
			t.Errorf("unexpected fallback request %s", r.URL)
		}
		if r.URL.Query().Get("page") == "1" {
			resp := apiResponse(http.StatusOK, `[{
				"web_url":"https://git.example.org/team/first",
				"http_url_to_repo":"https://git.example.org/team/first.git"
			}]`)
			resp.Header.Set("X-Next-Page", "2")
			return resp, nil
		}
		return apiResponse(http.StatusNotFound, "{}"), nil
	})
	gl := newGitlabRepoProvider("git.example.org")
	client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	gl.client = client
	repos := make(chan remoteRepo, 1)
	err = gl.listRepos(context.Background(), "team", true, repos)
	if !errors.Is(err, gitlab.ErrNotFound) || len(repos) != 1 {
		t.Fatalf("expected a failed second page after one project, got %v and %d projects", err, len(repos))
	}
}

func TestGitHubOrganizationLookupFailureStopsDiscovery(t *testing.T) {
	gh := newGithubRepoProvider()
	gh.client = github.NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/orgs/team" {
			t.Fatalf("unexpected fallback request %s", r.URL)
		}
		return apiResponse(http.StatusForbidden, "{}"), nil
	})})
	if err := gh.listRepos(context.Background(), "team", true, make(chan remoteRepo)); err == nil {
		t.Fatal("expected the permission error to stop discovery")
	}
}
