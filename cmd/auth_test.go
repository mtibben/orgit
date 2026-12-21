package cmd

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gitlab "github.com/xanzy/go-gitlab"
)

// Keep tests independent of the developer's CLI logins, environment and netrc.
func authHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "GITLAB_HOST"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", home)
	return home
}

func authHelper(t *testing.T, name, body string) {
	t.Helper()
	home := os.Getenv("HOME")
	t.Setenv("PATH", home+":/bin:/usr/bin")
	if err := os.WriteFile(filepath.Join(home, name), []byte("#!/usr/bin/env bash\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestAPITokenPrecedence(t *testing.T) {
	home := authHome(t)
	authHelper(t, "gh", "exit 2")
	authHelper(t, "glab", "exit 2")
	writeFile(t, filepath.Join(home, ".netrc"), `machine api.github.com login user password github-file
machine gitlab.com login user password gitlab-file
machine git.example.org login user password custom-file
`)
	check := func(host, want string) {
		t.Helper()
		got, err := apiToken(context.Background(), host)
		if err != nil || got != want {
			t.Fatalf("wrong credential source for %s (error %v)", host, err)
		}
	}
	check("github.com", "github-file")
	check("gitlab.com", "gitlab-file")
	check("git.example.org", "custom-file")

	t.Setenv("GITHUB_TOKEN", "github-env")
	check("github.com", "github-env")
	t.Setenv("GH_TOKEN", "gh-env")
	check("github.com", "gh-env")
	t.Setenv("GITLAB_ACCESS_TOKEN", "access-env")
	check("gitlab.com", "access-env")
	t.Setenv("GLAB_TOKEN", "glab-env")
	check("gitlab.com", "glab-env")
	t.Setenv("GITLAB_TOKEN", "gitlab-env")
	check("gitlab.com", "gitlab-env")
	check("git.example.org", "custom-file")
	t.Setenv("GITLAB_HOST", "git.example.org")
	check("git.example.org", "gitlab-env")
	check("gitlab.com", "gitlab-file")
}

func TestGitlabCLIUsesOnlyRequestedHost(t *testing.T) {
	authHome(t)
	for _, key := range []string{"GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "CI_JOB_TOKEN"} {
		t.Setenv(key, "other-host")
	}
	authHelper(t, "glab", `
[[ "$*" == "auth git-credential get" ]] || exit 2
[[ -z "$GITLAB_TOKEN$GLAB_TOKEN$GITLAB_ACCESS_TOKEN$OAUTH_TOKEN$CI_JOB_TOKEN" ]] || exit 2
[[ "$GITLAB_HOST" == "git.example.org:8443" ]] || exit 2
read -r protocol
read -r host
[[ "$protocol" == "protocol=https" && "$host" == "host=$GITLAB_HOST" ]] || exit 2
printf 'username=example\npassword=custom=token\n\n'
`)
	got, err := apiToken(context.Background(), "git.example.org:8443")
	if err != nil || got != "custom=token" {
		t.Fatalf("did not resolve the host-specific credential: %v", err)
	}
}

func TestAPIHelperFailure(t *testing.T) {
	authHome(t)
	for _, host := range []string{"github.com", "gitlab.com"} {
		if token, err := apiToken(context.Background(), host); err != nil || token != "" {
			t.Fatalf("expected anonymous access without CLI for %s: %v", host, err)
		}
	}
	for _, tc := range []struct {
		status    string
		wantError bool
	}{{"1", false}, {"2", true}} {
		authHelper(t, "gh", "echo secret-output; echo secret-diagnostic >&2; exit "+tc.status)
		token, err := apiToken(context.Background(), "github.com")
		if token != "" || (err != nil) != tc.wantError || (err != nil && strings.Contains(err.Error(), "secret")) {
			t.Fatalf("unexpected result or leaked helper output for exit %s", tc.status)
		}
	}
}

func TestSyncCancelsCredentialLookup(t *testing.T) {
	authHome(t)
	authHelper(t, "gh", "exec sleep 30")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := doSync(ctx, "github.com/team", false, false, false, false, NewProgressLogger("quiet"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation during credential lookup, got %v", err)
	}
}

func TestGithubCLIOncePerSync(t *testing.T) {
	home := authHome(t)
	authHelper(t, "gh", `
[[ "$*" == "auth token --hostname github.com" ]] || exit 2
echo lookup >> "$HOME/calls"
echo test-token
`)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer test-token" || strings.Contains(r.URL.String(), "test-token") {
			t.Error("expected a bearer token only in the authorization header")
		}
		if r.URL.Path == "/orgs/team/repos" {
			return apiResponse(http.StatusOK, "[]"), nil
		}
		return apiResponse(http.StatusNotFound, "{}"), nil
	})
	for i := 1; i <= 2; i++ {
		p, err := RepoProviderFor("github.com/team")
		if err != nil {
			t.Fatal(err)
		}
		gh := p.(GithubRepoProvider)
		if err := gh.ListReposByOrg(context.Background(), "team", true, make(chan RemoteRepo)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range tidyLookupLimit {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := p.GetRepo(context.Background(), "team/project"); !errors.Is(err, ErrRepoNotFound) {
					t.Errorf("unexpected lookup result: %v", err)
				}
			}()
		}
		wg.Wait()
		checkFile(t, filepath.Join(home, "calls"), strings.Repeat("lookup\n", i))
	}
}

func TestAPIRejectsCrossOriginRedirect(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	for _, target := range []string{"https://other.example.org/repo", "http://api.github.com/repo", "https://api.github.com:8443/repo", "https://api.github.com/moved"} {
		t.Run(target, func(t *testing.T) {
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			followed := false
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/repos/team/project" {
					resp := apiResponse(http.StatusMovedPermanently, "")
					resp.Header.Set("Location", target)
					return resp, nil
				}
				followed = true
				return apiResponse(http.StatusOK, `{"clone_url":"https://github.com/team/moved.git"}`), nil
			})
			_, err := NewGithubRepoProvider().GetRepo(context.Background(), "team/project")
			allowed := target == "https://api.github.com/moved"
			if followed != allowed || (err == nil) != allowed {
				t.Fatalf("redirect followed = %v, error = %v", followed, err)
			}
		})
	}
}

func TestGitlabAPIAuthentication(t *testing.T) {
	for _, token := range []string{"", "test-token"} {
		gl := NewGitlabRepoProvider("git.example.org")
		gl.authenticated = token != ""
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Values("Private-Token") != nil {
				t.Error("unexpected private token header")
			}
			if token == "" && r.Header.Get("Authorization") != "" || token != "" && r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("incorrect authorization header")
			}
			if r.URL.Path == "/api/v4/projects/team/private" {
				return apiResponse(http.StatusNotFound, "{}"), nil
			}
			if r.URL.Query().Has("min_access_level") != gl.authenticated {
				t.Error("developer membership filter should apply only to authenticated listings")
			}
			return apiResponse(http.StatusOK, "[]"), nil
		})
		client, err := newGitlabClient(token, gitlab.WithHTTPClient(&http.Client{Transport: transport}))
		if err != nil {
			t.Fatal(err)
		}
		gl.client = client
		if err := gl.ListRepos(context.Background(), "team", true, make(chan RemoteRepo)); err != nil {
			t.Fatal(err)
		}
		want := ErrRepoNotFound
		if !gl.authenticated {
			want = errRepoVisibilityUnknown
		}
		if _, err := gl.GetRepo(context.Background(), "team/private"); !errors.Is(err, want) {
			t.Fatalf("wrong visibility handling: %v", err)
		}
	}
}

func TestAPIRejectionDoesNotExposeTokenOrRetryAnonymously(t *testing.T) {
	const token = "example-secret"
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("unexpected anonymous request")
				}
				return apiResponse(status, `{"message":"rejected example-secret"}`), nil
			})
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = transport
			t.Setenv("GH_TOKEN", token)
			gl := NewGitlabRepoProvider("git.example.org")
			client, err := newGitlabClient(token, gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			gl.client = client
			gl.authenticated = true
			for _, provider := range []RepoProvider{NewGithubRepoProvider(), gl} {
				err := provider.ListRepos(context.Background(), "team", true, make(chan RemoteRepo))
				if err == nil || strings.Contains(err.Error(), token) {
					t.Errorf("%T did not report rejection safely", provider)
				}
			}
		})
	}
}

func TestTidyKeepsPrivateGitlabCheckoutWithoutCredentials(t *testing.T) {
	workspace := gitWorkspace(t)
	private := filepath.Join(workspace, "git.example.org/team/private")
	git(t, workspace, "init", private)
	writeFile(t, filepath.Join(private, "notes"), "keep")
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v4/groups/team/projects":
			return apiResponse(http.StatusOK, `[{"web_url":"https://git.example.org/team/public","http_url_to_repo":"https://git.example.org/team/public.git"}]`), nil
		case "/api/v4/projects/team/private":
			return apiResponse(http.StatusNotFound, "{}"), nil
		default:
			t.Errorf("unexpected request %s", r.URL)
			return apiResponse(http.StatusBadRequest, "{}"), nil
		}
	})
	gl := NewGitlabRepoProvider("git.example.org")
	client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	gl.client = client
	useProvider(t, gl)
	if err := doSync(context.Background(), "git.example.org/team", false, false, false, true, NewProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(private, "notes"), "keep")
	checkAbsent(t, filepath.Join(workspace, ".trash/git.example.org/team/private"))
}
