package main

import (
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/hashicorp/go-retryablehttp"
	gitlab "github.com/xanzy/go-gitlab"
	"golang.org/x/time/rate"
)

// go-gitlab replaces its limiter on the first response, which can race
// with concurrent first requests. Install one stable limiter per client.
func newGitlabClient(token string, options ...gitlab.ClientOptionFunc) (*gitlab.Client, error) {
	limiter := &gitlabLimiter{}
	options = append(options, gitlab.WithCustomLimiter(limiter), gitlab.WithResponseLogHook(limiter.observe))
	if token != "" {
		// GitLab accepts both OAuth and personal access tokens as bearer tokens.
		return gitlab.NewOAuthClient(token, options...)
	}
	// NewClient sets PRIVATE-TOKEN even for an empty token.
	options = append(options, gitlab.WithRequestLogHook(func(_ retryablehttp.Logger, req *http.Request, _ int) {
		req.Header.Del("Private-Token")
	}))
	return gitlab.NewClient("", options...)
}

type gitlabLimiter struct {
	mu      sync.Mutex
	initial int
	limit   *rate.Limiter
}

func (l *gitlabLimiter) Wait(ctx context.Context) error {
	l.mu.Lock()
	limit := l.limit
	if limit == nil && l.initial < gitlabPageLimit {
		l.initial++
	}
	l.mu.Unlock()
	if limit == nil {
		return ctx.Err()
	}
	return limit.Wait(ctx)
}

func (l *gitlabLimiter) observe(_ retryablehttp.Logger, resp *http.Response) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit != nil {
		return
	}
	perMinute, err := strconv.Atoi(resp.Header.Get("RateLimit-Limit"))
	if err != nil || perMinute <= 0 {
		// A speculative error may arrive before the first usable header.
		return
	}
	// Match go-gitlab's sustained rate and burst, accounting for
	// the initial batch that started before we learned the server's limit.
	perSecond := float64(perMinute) / 60
	l.limit = rate.NewLimiter(rate.Limit(perSecond*0.66), max(1, int(perSecond*0.33)))
	for range l.initial {
		l.limit.Reserve()
	}
}
