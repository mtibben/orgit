package cmd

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
	err := listGitlabProjects(ctx, make(chan RemoteRepo), func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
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
			err := listGitlabProjects(ctx, make(chan RemoteRepo), func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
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
	}{
		{"missing page", 404, "2", "2", "2"},
		{"wrong page", 200, "1", "2", "2"},
		{"changed total", 200, "2", "2", "1"},
		{"early end", 200, "2", "3", "3"},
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
					return resp, nil
				case "2":
					resp := apiResponse(tc.status, "[]")
					resp.Header.Set("X-Page", tc.current)
					resp.Header.Set("X-Total-Pages", tc.total)
					return resp, nil
				default:
					return apiResponse(200, "[]"), nil
				}
			})
			gl := NewGitlabRepoProvider("git.example.org")
			client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			gl.client = client
			useProvider(t, gl)
			if err := doSync(context.Background(), "git.example.org/team", false, false, false, true, NewProgressLogger("quiet")); err == nil {
				t.Fatal("accepted incomplete listing")
			}
			checkFile(t, notes, "local")
			checkAbsent(t, filepath.Join(w, trashDir))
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
	limiter.observe(nil, apiResponse(404, "{}"))
	resp := apiResponse(200, "[]")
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
			resp := apiResponse(200, "[]")
			resp.Header.Set("X-Next-Page", tc.header)
			n, _ := strconv.Atoi(tc.header)
			p := gitlabPage{number: 1, response: &gitlab.Response{Response: resp, NextPage: n, NextLink: tc.link}}
			next, _, err := p.pagination(0)
			if next != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("next page %d, error %v", next, err)
			}
		})
	}
}
