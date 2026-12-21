package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "GITLAB_HOST", "GITLAB_URI", "GL_HOST"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", home)
	return home
}

// Run the test binary as a real credential helper so lookup, argument passing
// and process cancellation work the same way on Windows and Unix.
func TestMain(m *testing.M) {
	if mode := os.Getenv("ORGIT_TEST_AUTH_HELPER"); mode != "" {
		os.Exit(runAuthHelper(mode))
	}
	os.Exit(m.Run())
}

func runAuthHelper(mode string) int {
	switch mode {
	case "github":
		if strings.Join(os.Args[1:], " ") != "auth token --hostname github.com" {
			return 2
		}
		f, err := os.OpenFile(filepath.Join(os.Getenv("HOME"), "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 2
		}
		_, writeErr := fmt.Fprintln(f, "lookup")
		if err := f.Close(); err != nil || writeErr != nil {
			return 2
		}
		fmt.Println("test-token")
		return 0
	case "gitlab":
		if strings.Join(os.Args[1:], " ") != "auth git-credential get" {
			return 2
		}
		for _, key := range []string{"GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "CI_JOB_TOKEN", "GITLAB_URI", "GL_HOST"} {
			if os.Getenv(key) != "" {
				return 2
			}
		}
		input, err := io.ReadAll(os.Stdin)
		if err != nil || os.Getenv("GITLAB_HOST") != "git.example.org:8443" || string(input) != "protocol=https\nhost=git.example.org:8443\n\n" {
			return 2
		}
		fmt.Print("username=example\npassword=custom=token\n\n")
		return 0
	case "wait":
		time.Sleep(30 * time.Second)
	case "missing", "failure":
		fmt.Println("secret-output")
		fmt.Fprintln(os.Stderr, "secret-diagnostic")
		if mode == "missing" {
			return 1
		}
	}
	return 2
}

func authHelper(t *testing.T, name, mode string) {
	t.Helper()
	t.Setenv("ORGIT_TEST_AUTH_HELPER", mode)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(os.Getenv("HOME"), name)
	// Windows locks running executables. Give its helper a separate file
	// so the test can remove it while the main process is still running.
	if runtime.GOOS != "windows" && os.Link(exe, dest) == nil {
		return
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, data, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestAPITokenPrecedence(t *testing.T) {
	home := authHome(t)
	authHelper(t, "gh", "failure")
	authHelper(t, "glab", "failure")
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

func TestGitlabEnvironmentTokenScope(t *testing.T) {
	home := authHome(t)
	t.Setenv("GITLAB_TOKEN", "env-token")
	writeFile(t, filepath.Join(home, ".netrc"), "machine gitlab.com login user password public-file\n")
	for _, tc := range []struct {
		name, host, uri, alias, request, want string
	}{
		{"default", "", "", "", "gitlab.com", "env-token"},
		{"private URI excludes public service", "", "https://git.example.org", "", "gitlab.com", "public-file"},
		{"private URI", "", "https://git.example.org/", "", "git.example.org", "env-token"},
		{"host URL", "https://git.example.org:8443", "", "", "git.example.org:8443", "env-token"},
		{"port mismatch", "", "https://git.example.org:8443", "", "git.example.org", ""},
		{"equivalent targets", "git.example.org", "https://GIT.EXAMPLE.ORG:443/", "", "git.example.org", "env-token"},
		{"conflict public", "gitlab.com", "git.example.org", "", "gitlab.com", "public-file"},
		{"conflict private", "gitlab.com", "git.example.org", "", "git.example.org", ""},
		{"alias", "", "", "git.example.org", "git.example.org", "env-token"},
		{"alias conflict", "gitlab.com", "", "git.example.org", "gitlab.com", "public-file"},
		{"invalid URI", "", "https://", "", "gitlab.com", "public-file"},
		{"plaintext URI", "", "http://gitlab.com", "", "gitlab.com", "public-file"},
		{"embedded credentials", "", "https://user@gitlab.com", "", "gitlab.com", "public-file"},
		{"unexpected path", "", "https://gitlab.com/team", "", "gitlab.com", "public-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITLAB_HOST", tc.host)
			t.Setenv("GITLAB_URI", tc.uri)
			t.Setenv("GL_HOST", tc.alias)
			got, err := apiToken(context.Background(), tc.request)
			if err != nil || got != tc.want {
				t.Fatalf("wrong credential source for %s (error %v)", tc.request, err)
			}
		})
	}
}

func TestGitlabCLIUsesOnlyRequestedHost(t *testing.T) {
	authHome(t)
	for _, key := range []string{"GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "CI_JOB_TOKEN"} {
		t.Setenv(key, "other-host")
	}
	t.Setenv("GITLAB_URI", "https://other.example.org")
	t.Setenv("GL_HOST", "other.example.org")
	authHelper(t, "glab", "gitlab")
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
	for _, mode := range []string{"missing", "failure"} {
		t.Run(mode, func(t *testing.T) {
			authHome(t)
			authHelper(t, "gh", mode)
			token, err := apiToken(context.Background(), "github.com")
			if token != "" || (err != nil) != (mode == "failure") || (err != nil && strings.Contains(err.Error(), "secret")) {
				t.Fatal("unexpected result or leaked helper output")
			}
		})
	}
}

func TestSyncCancelsCredentialLookup(t *testing.T) {
	authHome(t)
	authHelper(t, "gh", "wait")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := doSync(ctx, "github.com/team", false, false, false, false, newProgressLogger("quiet"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation during credential lookup, got %v", err)
	}
}

func TestGithubCLIOncePerSync(t *testing.T) {
	home := authHome(t)
	authHelper(t, "gh", "github")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer test-token" || strings.Contains(r.URL.String(), "test-token") {
			t.Error("expected a bearer token only in the authorization header")
		}
		switch r.URL.Path {
		case "/orgs/team":
			return apiResponse(http.StatusOK, "{}"), nil
		case "/orgs/team/repos":
			return apiResponse(http.StatusOK, "[]"), nil
		}
		return apiResponse(http.StatusNotFound, "{}"), nil
	})
	for i := 1; i <= 2; i++ {
		p, err := repoProviderFor(context.Background(), "github.com/team")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.listRepos(context.Background(), "team", true, make(chan remoteRepo)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range tidyLookupLimit {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := p.getRepo(context.Background(), "team/project"); !errors.Is(err, errRepoNotFound) {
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
			_, err := newGithubRepoProvider().getRepo(context.Background(), "team/project")
			allowed := target == "https://api.github.com/moved"
			if followed != allowed || (err == nil) != allowed {
				t.Fatalf("redirect followed = %v, error = %v", followed, err)
			}
		})
	}
}

func TestRejectedAPIRedirectKeepsCredentialsPrivate(t *testing.T) {
	const secret = "example-signed-value"
	t.Setenv("GH_TOKEN", "test-token")
	for _, provider := range []string{"github", "gitlab"} {
		for _, tc := range []struct {
			name, target string
			requests     int
		}{
			{"cross-origin", "https://login.example.org/sso?signature=" + secret, 1},
			{"invalid escape", "https://login.example.org/%zz?signature=" + secret, 1},
			{"redirect limit", "/loop?signature=" + secret, 10},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				var debug bytes.Buffer
				requests := 0
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					if requests > tc.requests {
						return nil, errors.New("unexpected additional request")
					}
					// Some servers repeat the signed redirect URL in the response body.
					resp := apiResponse(http.StatusFound, fmt.Sprintf(`{"message":%q}`, tc.target))
					resp.Header.Set("Location", tc.target)
					return resp, nil
				})
				var p repoProvider
				if provider == "github" {
					original := http.DefaultTransport
					t.Cleanup(func() { http.DefaultTransport = original })
					http.DefaultTransport = transport
					p = newGithubRepoProvider()
				} else {
					gl := newGitlabRepoProvider("gitlab.com")
					client, err := newGitlabClient("test-token",
						gitlab.WithHTTPClient(apiHTTPClient(transport)),
						gitlab.WithCustomLogger(log.New(&debug, "", 0)),
						gitlab.WithCustomRetryMax(0))
					if err != nil {
						t.Fatal(err)
					}
					gl.client = client
					p = gl
				}
				_, err := p.getRepo(context.Background(), "team/project")
				if requests != tc.requests {
					t.Errorf("got %d requests, want %d", requests, tc.requests)
				}
				if err == nil || !strings.Contains(err.Error(), "302") || strings.Contains(err.Error(), secret) {
					t.Error("expected a redirect error with the status and no signed URL")
				}
				if provider == "gitlab" && debug.Len() == 0 {
					t.Error("expected GitLab debug output")
				}
				if strings.Contains(debug.String(), secret) {
					t.Error("signed URL leaked to debug log")
				}
			})
		}
	}
}

func TestGitlabAPIAuthentication(t *testing.T) {
	for _, token := range []string{"", "test-token"} {
		gl := newGitlabRepoProvider("git.example.org")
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
		if err := gl.listRepos(context.Background(), "team", true, make(chan remoteRepo)); err != nil {
			t.Fatal(err)
		}
		want := errRepoNotFound
		if !gl.authenticated {
			want = errRepoVisibilityUnknown
		}
		if _, err := gl.getRepo(context.Background(), "team/private"); !errors.Is(err, want) {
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
			gl := newGitlabRepoProvider("git.example.org")
			client, err := newGitlabClient(token, gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			gl.client = client
			gl.authenticated = true
			for _, provider := range []repoProvider{newGithubRepoProvider(), gl} {
				err := provider.listRepos(context.Background(), "team", true, make(chan remoteRepo))
				if err == nil || strings.Contains(err.Error(), token) {
					t.Errorf("%T did not report rejection safely", provider)
				}
			}
		})
	}
}

func TestGithubRedactsSpecializedAPIErrors(t *testing.T) {
	const token = "example-secret"
	t.Setenv("GH_TOKEN", token)
	for _, tc := range []struct {
		name, header, value, body string
		status                    int
	}{
		{"rate limit", "X-RateLimit-Remaining", "0", `{"message":"rejected example-secret"}`, http.StatusForbidden},
		{"secondary rate limit", "", "", `{"message":"rejected example-secret","documentation_url":"https://docs.github.com/#secondary-rate-limits"}`, http.StatusForbidden},
		{"two factor", "X-GitHub-OTP", "required; app", `{"message":"rejected example-secret"}`, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("unexpected anonymous request")
				}
				resp := apiResponse(tc.status, tc.body)
				if tc.header != "" {
					resp.Header.Set(tc.header, tc.value)
				}
				return resp, nil
			})
			err := newGithubRepoProvider().listRepos(context.Background(), "team", true, make(chan remoteRepo))
			if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "HTTP ") {
				t.Fatal("expected an API error with status and no echoed token")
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
	gl := newGitlabRepoProvider("git.example.org")
	client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	gl.client = client
	useProvider(t, gl)
	if err := doSync(context.Background(), "git.example.org/team", false, false, false, true, newProgressLogger("quiet")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(private, "notes"), "keep")
	checkAbsent(t, filepath.Join(workspace, ".trash/git.example.org/team/private"))
}
