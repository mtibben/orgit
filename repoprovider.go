package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/google/go-github/v57/github"
	"github.com/hashicorp/go-cleanhttp"
	gitlab "github.com/xanzy/go-gitlab"
)

const apiPageSize = 100

var KnownGitProviders = []RepoProvider{
	NewGithubRepoProvider(),
}

var ErrRepoNotFound = errors.New("repo not found")
var errInvalidRepoPath = errors.New("invalid repository path")
var errRepoVisibilityUnknown = errors.New("anonymous API lookup cannot distinguish missing and private repositories")

// GitHub uses different error types for rate limits and two-factor challenges.
// The HTTP response is available independently of the SDK's error type.
func githubAPIError(err error, resp *github.Response) error {
	if resp == nil {
		return err
	}
	return apiError(err, resp.Response)
}

func gitlabAPIError(err error) error {
	var gl *gitlab.ErrorResponse
	if errors.As(err, &gl) {
		return apiError(err, gl.Response)
	}
	return err
}

// Authentication failures can include server-supplied text that echoes credentials.
func apiError(err error, resp *http.Response) error {
	if resp == nil {
		return err
	}
	if isRedirectStatus(resp.StatusCode) {
		// The response body can echo the redirect target too.
		return fmt.Errorf("refused API redirect (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("API authentication failed (HTTP 401), check the token or CLI login for this host")
	}
	if resp.Request != nil {
		token := strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer ")
		if token != "" && strings.Contains(err.Error(), token) {
			return fmt.Errorf("API request failed (HTTP %d)", resp.StatusCode)
		}
	}
	return err
}

func init() {
	glabHosts := strings.Split(os.Getenv("GITLAB_HOSTS"), ",")
	glabHosts = append(glabHosts, "gitlab.com")
	slices.Sort(glabHosts)
	glabHosts = slices.Compact(glabHosts)

	for _, host := range glabHosts {
		KnownGitProviders = append(KnownGitProviders, NewGitlabRepoProvider(host))
	}
}

type RepoProvider interface {
	IsMatch(s string) bool
	NormaliseGitUrl(s string) string
	ListRepos(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error
	GetRepo(ctx context.Context, repoName string) (RemoteRepo, error)
}

func RepoProviderFor(s string) (RepoProvider, error) {
	return repoProviderFor(context.Background(), s)
}

func repoProviderFor(ctx context.Context, s string) (RepoProvider, error) {
	for _, provider := range KnownGitProviders {
		if !provider.IsMatch(s) {
			continue
		}
		// Share connections and rate limits between discovery and tidy, but
		// keep credentials local to this sync instead of caching them globally.
		switch p := provider.(type) {
		case GithubRepoProvider:
			if err := p.initClient(ctx); err != nil {
				return nil, err
			}
			return p, nil
		case GitlabRepoProvider:
			if err := p.initClient(ctx); err != nil {
				return nil, err
			}
			return p, nil
		default:
			return provider, nil
		}
	}
	return nil, fmt.Errorf("unknown repository provider for %q. For self-hosted GitLab, add the hostname to GITLAB_HOSTS", s)
}

type genericRepoProvider struct {
	prefix       string
	appendPrefix string
	appendSuffix string
}

func (p genericRepoProvider) IsMatch(s string) bool {
	return strings.HasPrefix(s, p.prefix)
}

func (p genericRepoProvider) NormaliseGitUrl(s string) string {
	return p.appendPrefix + strings.TrimRight(s, "/") + p.appendSuffix
}

type GithubRepoProvider struct {
	genericRepoProvider
	client *github.Client
}

func NewGithubRepoProvider() GithubRepoProvider {
	return GithubRepoProvider{
		genericRepoProvider: genericRepoProvider{
			prefix:       "github.com/",
			appendPrefix: "https://",
			appendSuffix: ".git",
		},
	}
}

func (gh *GithubRepoProvider) initClient(ctx context.Context) error {
	if gh.client != nil {
		return nil
	}
	token, err := apiToken(ctx, "github.com")
	if err != nil {
		return err
	}
	gh.client = github.NewClient(apiHTTPClient(http.DefaultTransport))
	if token != "" {
		gh.client = gh.client.WithAuthToken(token)
	}
	return nil
}

func (gh GithubRepoProvider) GetRepo(ctx context.Context, repoPath string) (RemoteRepo, error) {
	// GitHub has no subgroups. Taking the last two components of a nested
	// checkout would query a different owner and could imply a false move.
	owner, repo, ok := strings.Cut(repoPath, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return RemoteRepo{}, fmt.Errorf("%w for GitHub: %q", errInvalidRepoPath, repoPath)
	}

	if err := gh.initClient(ctx); err != nil {
		return RemoteRepo{}, err
	}
	r, resp, err := gh.client.Repositories.Get(ctx, owner, repo)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			// Git may have access over SSH even when the API request was anonymous.
			if resp.Request == nil || resp.Request.Header.Get("Authorization") == "" {
				return RemoteRepo{}, errRepoVisibilityUnknown
			}
			return RemoteRepo{}, ErrRepoNotFound
		}
		return RemoteRepo{}, fmt.Errorf("error getting repo %s/%s: %w", owner, repo, githubAPIError(err, resp))
	}

	return githubRemoteRepo(r), nil
}

func githubRemoteRepo(repo *github.Repository) RemoteRepo {
	return RemoteRepo{
		RepoName:      MustParseRepoName(repo.GetCloneURL()),
		CloneUrl:      repo.GetCloneURL(),
		IsArchived:    repo.GetArchived(),
		DefaultBranch: repo.GetDefaultBranch(),
	}
}

func (gh GithubRepoProvider) ListRepos(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	if err := gh.initClient(ctx); err != nil {
		return err
	}
	_, resp, err := gh.client.Organizations.Get(ctx, org)
	if err == nil {
		return gh.ListReposByOrg(ctx, org, includeArchived, remoteRepoChan)
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("couldn't look up GitHub organization %q: %w", org, githubAPIError(err, resp))
	}

	return gh.ListReposByUser(ctx, org, includeArchived, remoteRepoChan)
}

func (gh GithubRepoProvider) ListReposByUser(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	if err := gh.initClient(ctx); err != nil {
		return err
	}
	opt := &github.RepositoryListByUserOptions{
		ListOptions: github.ListOptions{
			PerPage: apiPageSize,
		},
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("cancelled listing Github repos for user %s: %w", org, ctx.Err())
		default:
			repos, resp, err := gh.client.Repositories.ListByUser(ctx, org, opt)
			if err != nil {
				return fmt.Errorf("error listing repos for user %s: %w", org, githubAPIError(err, resp))
			}

			for _, repo := range repos {
				if repo.GetArchived() && !includeArchived {
					continue
				}
				select {
				case remoteRepoChan <- githubRemoteRepo(repo):
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			if resp.NextPage == 0 {
				return nil
			}
			opt.Page = resp.NextPage
		}
	}
}

func (gh GithubRepoProvider) ListReposByOrg(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	if err := gh.initClient(ctx); err != nil {
		return err
	}
	opt := &github.RepositoryListByOrgOptions{
		ListOptions: github.ListOptions{
			PerPage: apiPageSize,
		},
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("cancelled listing Github repos for org %s: %w", org, ctx.Err())
		default:
			repos, resp, err := gh.client.Repositories.ListByOrg(ctx, org, opt)
			if err != nil {
				return fmt.Errorf("error listing repos for org %s: %w", org, githubAPIError(err, resp))
			}

			for _, repo := range repos {
				if repo.GetArchived() && !includeArchived {
					continue
				}
				select {
				case remoteRepoChan <- githubRemoteRepo(repo):
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			if resp.NextPage == 0 {
				return nil
			}
			opt.Page = resp.NextPage
		}
	}
}

type GitlabRepoProvider struct {
	genericRepoProvider
	host          string
	client        *gitlab.Client
	authenticated bool
}

func NewGitlabRepoProvider(host string) GitlabRepoProvider {
	return GitlabRepoProvider{
		genericRepoProvider: genericRepoProvider{
			prefix:       fmt.Sprintf("%s/", host),
			appendPrefix: "https://",
			appendSuffix: ".git",
		},
		host: host,
	}
}

func (gl *GitlabRepoProvider) initClient(ctx context.Context) error {
	if gl.client != nil {
		return nil
	}
	token, err := apiToken(ctx, gl.host)
	if err != nil {
		return err
	}
	options := []gitlab.ClientOptionFunc{
		gitlab.WithBaseURL("https://" + gl.host),
		gitlab.WithHTTPClient(apiHTTPClient(cleanhttp.DefaultPooledTransport())),
	}
	if logLevelFlag == "debug" {
		options = append(options, gitlab.WithCustomLogger(log.New(os.Stderr, "", log.LstdFlags)))
	}

	gl.client, err = newGitlabClient(token, options...)
	if err != nil {
		return fmt.Errorf("error creating gitlab client: %w", err)
	}
	gl.authenticated = token != ""
	return nil
}

var errGitlabGroupNotFound = errors.New("GitLab group not found")

func (gl GitlabRepoProvider) ListRepos(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	if err := gl.initClient(ctx); err != nil {
		return err
	}

	err := gl.ListReposByOrg(ctx, gl.client, org, includeArchived, remoteRepoChan)
	if errors.Is(err, errGitlabGroupNotFound) {
		err = gl.ListReposByUser(ctx, gl.client, org, includeArchived, remoteRepoChan)
	}
	return gitlabAPIError(err)
}

func (gl GitlabRepoProvider) ListReposByOrg(ctx context.Context, client *gitlab.Client, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	opt := gitlab.ListGroupProjectsOptions{
		ListOptions:      defaultGitlabListOptions,
		IncludeSubGroups: gitlab.Ptr(true),
	}
	if gl.authenticated {
		opt.MinAccessLevel = gitlab.Ptr(gitlab.DeveloperPermissions)
	}
	if !includeArchived {
		opt.Archived = gitlab.Ptr(false)
	}

	return listGitlabProjects(ctx, remoteRepoChan, func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
		options := opt
		options.Page = page
		projects, resp, err := client.Groups.ListGroupProjects(org, &options, gitlab.WithContext(ctx))
		// A missing later page means we have an incomplete group listing.
		if page == 1 && errors.Is(err, gitlab.ErrNotFound) {
			return nil, nil, errGitlabGroupNotFound
		}
		return projects, resp, err
	})
}

var defaultGitlabListOptions = gitlab.ListOptions{
	PerPage: apiPageSize,
	OrderBy: "id",
	Sort:    "desc", // newest first, older repos have more chance of being archived
}

func (gl GitlabRepoProvider) ListReposByUser(ctx context.Context, client *gitlab.Client, user string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	opt := gitlab.ListProjectsOptions{
		ListOptions: defaultGitlabListOptions,
	}
	if gl.authenticated {
		opt.MinAccessLevel = gitlab.Ptr(gitlab.DeveloperPermissions)
	}
	if !includeArchived {
		opt.Archived = gitlab.Ptr(false)
	}

	return listGitlabProjects(ctx, remoteRepoChan, func(ctx context.Context, page int) ([]*gitlab.Project, *gitlab.Response, error) {
		options := opt
		options.Page = page
		return client.Projects.ListUserProjects(user, &options, gitlab.WithContext(ctx))
	})
}

func (gl GitlabRepoProvider) GetRepo(ctx context.Context, repoName string) (RemoteRepo, error) {
	if err := gl.initClient(ctx); err != nil {
		return RemoteRepo{}, err
	}

	p, _, err := gl.client.Projects.GetProject(repoName, nil, gitlab.WithContext(ctx))
	if errors.Is(err, gitlab.ErrNotFound) {
		if !gl.authenticated {
			return RemoteRepo{}, errRepoVisibilityUnknown
		}
		return RemoteRepo{}, ErrRepoNotFound
	}
	if err != nil {
		return RemoteRepo{}, fmt.Errorf("error getting project %s: %w", repoName, gitlabAPIError(err))
	}

	return RemoteRepo{
		RepoName:      MustParseRepoName(p.WebURL),
		CloneUrl:      p.HTTPURLToRepo,
		IsArchived:    p.Archived,
		DefaultBranch: p.DefaultBranch,
	}, nil
}
