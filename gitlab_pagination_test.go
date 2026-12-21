package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	gitlab "github.com/xanzy/go-gitlab"
)

// Keep page 3 pending until both subsequent requests have started. Neither
// the speculative failure nor a blocked request may spoil a complete listing.
func TestGitlabEagerWithoutTotal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ahead := make(chan struct{}, 2)
	stopped := make(chan struct{})
	err := listGitlabProjects(ctx, make(chan remoteRepo), func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
		switch page {
		case 1, 2:
			return nil, &gitlab.Response{NextPage: page + 1}, nil
		case 3:
			for range 2 {
				select {
				case <-ahead:
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
			return nil, &gitlab.Response{}, nil
		case 4:
			ahead <- struct{}{}
			return nil, nil, gitlab.ErrNotFound
		case 5:
			ahead <- struct{}{}
			<-ctx.Done()
			close(stopped)
			return nil, nil, ctx.Err()
		default:
			t.Errorf("read past the window to page %d", page)
			return nil, nil, gitlab.ErrNotFound
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("returned before cancelling the unused page")
	}
}

func TestGitlabJumpBeyondWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	repos := make(chan remoteRepo, 3)
	skipped := make(chan struct{}, 2)
	err := listGitlabProjects(ctx, repos, func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
		switch page {
		case 1:
			return nil, &gitlab.Response{NextPage: 7}, nil
		case 2, 3:
			<-ctx.Done()
			skipped <- struct{}{}
			return nil, nil, ctx.Err()
		case 7:
			// Both skipped requests must stop before this page can finish.
			for range 2 {
				select {
				case <-skipped:
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
			return []*gitlab.Project{{RepositoryAccessLevel: "disabled"}, {WebURL: "https://git.example.org/team/current"}}, &gitlab.Response{TotalPages: 7}, nil
		default:
			return nil, nil, gitlab.ErrNotFound
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 || (<-repos).name.path != "team/current" {
		t.Fatal("expected only the enabled project from page 7")
	}
}

func TestGitlabSpeculativeFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		next, total int
		required    bool
	}{
		{"single page", 0, 0, false},
		{"known end", 0, 1, false},
		{"skipped page", 3, 0, false},
		{"required page", 2, 0, true},
		{"required by total", 2, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			failed := make(chan struct{})
			failure := errors.New("page 2 failed")
			err := listGitlabProjects(ctx, make(chan remoteRepo), func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
				switch page {
				case 1:
					select {
					case <-failed:
						return nil, &gitlab.Response{NextPage: tc.next, TotalPages: tc.total}, nil
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					}
				case 2:
					close(failed)
					return nil, nil, failure
				default:
					return nil, &gitlab.Response{}, nil
				}
			})
			if tc.required && !errors.Is(err, failure) || !tc.required && err != nil {
				t.Fatalf("required=%t, got %v", tc.required, err)
			}
		})
	}
}

func TestGitlabPartialListingPreventsTidy(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		status                     int
		current, firstTotal, total string
		firstItems, items          string
	}{
		{"missing page", 404, "2", "2", "2", "", ""},
		{"wrong page", 200, "1", "2", "2", "", ""},
		{"changed page count", 200, "2", "2", "1", "", ""},
		{"early end", 200, "2", "3", "3", "", ""},
		{"project added", 200, "2", "2", "2", "151", "150"},
		{"project removed", 200, "2", "2", "2", "150", "151"},
		{"all projects removed", 200, "2", "", "", "150", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := t.TempDir()
			t.Setenv("ORGIT_WORKSPACE", w)
			notes := filepath.Join(w, "git.example.org/team/notes")
			writeFile(t, notes, "local")
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/v4/groups/team/projects" {
					t.Errorf("unexpected request %s", r.URL)
				}
				switch r.URL.Query().Get("page") {
				case "1":
					resp := apiResponse(200, `[{"web_url":"https://git.example.org/team/first","http_url_to_repo":"https://git.example.org/team/first.git"}]`)
					resp.Header.Set("X-Next-Page", "2")
					resp.Header.Set("X-Total-Pages", tc.firstTotal)
					resp.Header.Set("X-Total", tc.firstItems)
					return resp, nil
				case "2":
					resp := apiResponse(tc.status, "[]")
					resp.Header.Set("X-Page", tc.current)
					resp.Header.Set("X-Total-Pages", tc.total)
					resp.Header.Set("X-Total", tc.items)
					return resp, nil
				default:
					return apiResponse(200, "[]"), nil
				}
			})
			gl := newGitlabRepoProvider("git.example.org")
			client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			gl.client = client
			useProvider(t, gl)
			if err := doSync(context.Background(), "git.example.org/team", false, false, false, true, newProgressLogger("quiet")); err == nil {
				t.Fatal("accepted incomplete listing")
			}
			checkFile(t, notes, "local")
			checkAbsent(t, filepath.Join(w, trashDir))
		})
	}
}

func TestGitlabItemCountsAcrossPages(t *testing.T) {
	for _, tc := range []struct {
		name    string
		counts  [3]int
		wantErr bool
	}{
		{"consistent", [3]int{250, 250, 250}, false},
		{"missing middle header", [3]int{250, 0, 250}, false},
		{"changed after missing header", [3]int{250, 0, 251}, true},
		{"first header missing", [3]int{0, 250, 249}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := make(chan remoteRepo, 3)
			err := listGitlabProjects(context.Background(), repos, func(_ context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
				if page > 3 {
					return nil, nil, gitlab.ErrNotFound
				}
				resp := &gitlab.Response{TotalItems: tc.counts[page-1]}
				if page < 3 {
					resp.NextPage = page + 1
				}
				return []*gitlab.Project{{WebURL: "https://git.example.org/team/p" + strconv.Itoa(page)}}, resp, nil
			})
			if tc.wantErr {
				if err == nil || len(repos) != 2 {
					t.Fatalf("expected failure before emitting page 3, got %d repos and %v", len(repos), err)
				}
			} else if err != nil || len(repos) != 3 {
				t.Fatalf("expected all three pages, got %d repos and %v", len(repos), err)
			}
		})
	}
}

func TestGitlabRateLimitAfterEagerRequests(t *testing.T) {
	limiter := &gitlabLimiter{}
	for range 3 {
		if err := limiter.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	limiter.observe(nil, &http.Response{StatusCode: http.StatusNotFound})
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	resp.Header.Set("RateLimit-Limit", "60")
	limiter.observe(nil, resp)
	if limiter.limit == nil || limiter.limit.TokensAt(time.Time{}) > -1 {
		t.Fatal("initial requests did not count against the server rate limit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := limiter.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestGitlabNextPageMetadata(t *testing.T) {
	for _, tc := range []struct {
		name         string
		header, link string
		want         int
	}{
		{"link only", "", "?page=3", 3},
		{"matching headers", "2", "?page=2", 2},
		{"conflicting headers", "2", "?page=3", 0},
		{"malformed header", "invalid", "", 0},
		{"missing number", "", "?per_page=100", 0},
		{"repeated page", "1", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
			resp.Header.Set("X-Next-Page", tc.header)
			n, err := strconv.Atoi(tc.header)
			if err != nil {
				n = 0 // The SDK leaves NextPage unset for malformed headers.
			}
			p := gitlabPage{number: 1, response: &gitlab.Response{Response: resp, NextPage: n, NextLink: tc.link}}
			next, _, err := p.pagination(0)
			if next != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("next page %d, error %v", next, err)
			}
		})
	}
}
