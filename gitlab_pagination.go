package main

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"sync"

	gitlab "github.com/xanzy/go-gitlab"
)

const gitlabPageLimit = 3

type fetchGitlabPage func(context.Context, int) ([]*gitlab.Project, *gitlab.Response, error)

type gitlabPage struct {
	number   int
	projects []*gitlab.Project
	response *gitlab.Response
	err      error
}

type gitlabRequest struct {
	cancel context.CancelFunc
	result *gitlabPage
}

// A missing total allows non-contiguous next pages. Once GitLab supplies
// a total, a gap or early end could let tidy act on an incomplete listing.
func (p gitlabPage) pagination(last int) (int, int, error) {
	r := p.response
	if last == 0 {
		last = r.TotalPages
	}
	if r.CurrentPage != 0 && r.CurrentPage != p.number {
		return 0, 0, fmt.Errorf("requested GitLab page %d, received %d", p.number, r.CurrentPage)
	}
	if r.TotalPages != 0 && r.TotalPages != last {
		return 0, 0, fmt.Errorf("GitLab page count changed from %d to %d", last, r.TotalPages)
	}
	next := r.NextPage
	// The SDK reports zero for both an absent and a malformed header.
	if next == 0 && r.Response != nil {
		if raw := r.Header.Get("X-Next-Page"); raw != "" && raw != "0" {
			return 0, 0, fmt.Errorf("invalid GitLab next page after page %d", p.number)
		}
	}
	if r.NextLink != "" {
		// Use only the page number. All requests stay on the original endpoint.
		link, err := url.Parse(r.NextLink)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid GitLab next link on page %d", p.number)
		}
		n, err := strconv.Atoi(link.Query().Get("page"))
		if err != nil || n <= 0 || (next != 0 && n != next) {
			return 0, 0, fmt.Errorf("inconsistent GitLab next link on page %d", p.number)
		}
		next = n
	}
	if last != 0 {
		want := 0
		if p.number < last {
			want = p.number + 1
		}
		if p.number > last || next != want {
			return 0, 0, fmt.Errorf("inconsistent GitLab pagination on page %d of %d (next %d)", p.number, last, next)
		}
	} else if next != 0 && next <= p.number {
		return 0, 0, fmt.Errorf("invalid next GitLab page %d after %d", next, p.number)
	}
	return next, last, nil
}

// Only the reader owns the window. Completed pages and cancelled requests
// still occupy a slot until consumed, so a stalled page bounds read-ahead.
type gitlabPageWindow struct {
	pending map[int]*gitlabRequest
	results chan gitlabPage
	workers sync.WaitGroup
	fetch   fetchGitlabPage
}

func (w *gitlabPageWindow) reconcile(page, last int) error {
	for n, req := range w.pending {
		if n < page || (last != 0 && n > last) {
			req.cancel()
			if req.result != nil {
				delete(w.pending, n)
			}
			continue
		}
		// A speculative error matters only once the page is required.
		if req.result != nil && req.result.err != nil && (n == page || last != 0) {
			return req.result.err
		}
	}
	return nil
}

func (w *gitlabPageWindow) fill(ctx context.Context, page, last int) {
	for n := page; n > 0 && len(w.pending) < gitlabPageLimit && (last == 0 || n <= last); n++ {
		if w.pending[n] != nil {
			continue
		}
		child, cancel := context.WithCancel(ctx)
		w.pending[n] = &gitlabRequest{cancel: cancel}
		w.workers.Add(1)
		go func() {
			defer w.workers.Done()
			defer cancel()
			projects, resp, err := w.fetch(child, n)
			w.results <- gitlabPage{n, projects, resp, err}
		}()
	}
}

func (w *gitlabPageWindow) read(ctx context.Context, page, last int) (*gitlabPage, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := w.reconcile(page, last); err != nil {
			return nil, err
		}
		w.fill(ctx, page, last)
		if req := w.pending[page]; req != nil && req.result != nil {
			delete(w.pending, page)
			return req.result, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-w.results:
			w.pending[result.number].result = &result
		}
	}
}

func (p *gitlabPage) send(ctx context.Context, repos chan<- remoteRepo) error {
	for _, project := range p.projects {
		if project != nil && project.RepositoryAccessLevel == "disabled" {
			continue
		}
		repo, err := gitlabRemoteRepo(project)
		if err != nil {
			return err
		}
		select {
		case repos <- repo:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func listGitlabProjects(ctx context.Context, repos chan<- remoteRepo, fetch fetchGitlabPage) error {
	requestCtx, stop := context.WithCancel(ctx)
	window := gitlabPageWindow{
		pending: make(map[int]*gitlabRequest),
		results: make(chan gitlabPage, gitlabPageLimit),
		fetch:   fetch,
	}
	defer func() {
		stop()
		window.workers.Wait()
	}()

	itemCount := -1
	for page, last := 1, 0; page != 0; {
		result, err := window.read(requestCtx, page, last)
		if err != nil {
			return err
		}
		next, total, err := result.pagination(last)
		if err != nil {
			return err
		}
		// Offset pages can skip or repeat projects even when the page count
		// stays constant. Compare only confirmed pages, ignoring absent totals.
		r := result.response
		if r.TotalItems != 0 || (r.Response != nil && r.Header.Get("X-Total") != "") {
			if itemCount >= 0 && itemCount != r.TotalItems {
				return fmt.Errorf("GitLab project count changed from %d to %d on page %d", itemCount, r.TotalItems, page)
			}
			itemCount = r.TotalItems
		}
		if next == 0 {
			stop()
		}
		if err := result.send(ctx, repos); err != nil {
			return err
		}
		page, last = next, total
	}
	return ctx.Err()
}
