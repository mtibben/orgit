package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	gitlab "github.com/xanzy/go-gitlab"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitlabAPIHost(t *testing.T) {
	client, err := NewGitlabRepoProvider("git.example.org").getClient()
	if err != nil {
		t.Fatal(err)
	}
	if got := client.BaseURL().String(); got != "https://git.example.org/api/v4/" {
		t.Fatalf("unexpected API URL %s", got)
	}
}

func TestGitlabListingCancellation(t *testing.T) {
	gl := NewGitlabRepoProvider("git.example.org")
	for name, list := range map[string]func(context.Context, *gitlab.Client, string, bool, chan RemoteRepo) error{
		"group": gl.ListReposByOrg, "user": gl.ListReposByUser,
	} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-release:
					return nil, context.Canceled
				}
			})
			client, err := gitlab.NewClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- list(ctx, client, "group", true, make(chan RemoteRepo)) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("request never started")
			}
			cancel()
			select {
			case err := <-result:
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
	var pages []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		header := make(http.Header)
		if page == "1" {
			header.Set("X-Next-Page", "3")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	})
	client, err := gitlab.NewClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	gl := NewGitlabRepoProvider("git.example.org")
	if err := gl.ListReposByOrg(context.Background(), client, "group", true, make(chan RemoteRepo)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pages, []string{"1", "3"}) {
		t.Errorf("requested pages %v, want [1 3]", pages)
	}
}
