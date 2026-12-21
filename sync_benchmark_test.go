package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	gitlab "github.com/xanzy/go-gitlab"
)

// Simulate a fixed network delay so these benchmarks exercise request
// scheduling without contacting a live service.
const benchmarkLatency = 5 * time.Millisecond

func BenchmarkGitlabDiscovery(b *testing.B) {
	b.Run("known-total", func(b *testing.B) { benchmarkGitlabPages(b, true) })
	b.Run("unknown-total", func(b *testing.B) { benchmarkGitlabPages(b, false) })
}

func benchmarkGitlabPages(b *testing.B, knownTotal bool) {
	const pages = 16
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			return nil, err
		}
		select {
		case <-time.After(benchmarkLatency):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		resp := apiResponse(http.StatusOK, "[]")
		if knownTotal {
			resp.Header.Set("X-Total-Pages", strconv.Itoa(pages))
		}
		if page < pages {
			resp.Header.Set("X-Next-Page", strconv.Itoa(page+1))
		}
		return resp, nil
	})
	client, err := newGitlabClient("", gitlab.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		b.Fatal(err)
	}
	gl := newGitlabRepoProvider("git.example.org")
	repos := make(chan remoteRepo)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := gl.listReposByOrg(context.Background(), client, "team", true, repos); err != nil {
			b.Fatal(err)
		}
	}
}

type delayedProvider struct{ workspaceProvider }

func (delayedProvider) getRepo(context.Context, string) (remoteRepo, error) {
	time.Sleep(benchmarkLatency)
	return remoteRepo{}, errRepoNotFound
}

func BenchmarkTidyLookups(b *testing.B) {
	b.Setenv("ORGIT_WORKSPACE", b.TempDir())
	group := mustParseRepoName("git.example.org/team")
	for i := 0; i < 32; i++ {
		dir := filepath.Join(group.localPathAbsolute(), fmt.Sprintf("old-%02d", i), ".git")
		if err := os.MkdirAll(dir, 0755); err != nil {
			b.Fatal(err)
		}
	}
	repos := []syncTarget{testSyncTarget("current")}
	provider := &delayedProvider{}
	ignore, logger := getIgnorePatterns(), newProgressLogger("quiet")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan, err := planTidy(context.Background(), group, repos, provider, ignore, logger)
		if err != nil || len(plan.trash) != 32 {
			b.Fatalf("got %d moves, err %v", len(plan.trash), err)
		}
	}
}
