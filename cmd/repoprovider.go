package cmd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/google/go-github/v57/github"
	netrc "github.com/jdx/go-netrc"
	gitlab "github.com/xanzy/go-gitlab"
)

const apiPageSize = 100

var KnownGitProviders = []RepoProvider{
	NewGithubRepoProvider(),
}

var ErrRepoNotFound = errors.New("repo not found")
var errInvalidRepoPath = errors.New("invalid repository path")
var errRepoVisibilityUnknown = errors.New("anonymous GitHub lookup cannot distinguish missing and private repositories")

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
	for _, provider := range KnownGitProviders {
		if !provider.IsMatch(s) {
			continue
		}
		// Share connections and rate limits between discovery and tidy, but
		// keep credentials local to this sync instead of caching them globally.
		switch p := provider.(type) {
		case GithubRepoProvider:
			p.client = p.getClient()
			return p, nil
		case GitlabRepoProvider:
			client, err := p.getClient()
			if err != nil {
				return nil, err
			}
			p.client = client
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

func (gh GithubRepoProvider) getClient() *github.Client {
	if gh.client != nil {
		return gh.client
	}
	githubToken := getNetrcPasswordForMachine("api.github.com")

	if githubToken != "" {
		return github.NewClient(nil).WithAuthToken(githubToken)
	}

	return github.NewClient(nil)
}

func (gh GithubRepoProvider) GetRepo(ctx context.Context, repoPath string) (RemoteRepo, error) {
	// GitHub has no subgroups. Taking the last two components of a nested
	// checkout would query a different owner and could imply a false move.
	owner, repo, ok := strings.Cut(repoPath, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return RemoteRepo{}, fmt.Errorf("%w for GitHub: %q", errInvalidRepoPath, repoPath)
	}

	r, resp, err := gh.getClient().Repositories.Get(ctx, owner, repo)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			// Git may have access over SSH even when the API request was anonymous.
			if resp.Request == nil || resp.Request.Header.Get("Authorization") == "" {
				return RemoteRepo{}, errRepoVisibilityUnknown
			}
			return RemoteRepo{}, ErrRepoNotFound
		}
		return RemoteRepo{}, fmt.Errorf("error getting repo %s/%s: %w", owner, repo, err)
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
	client := gh.getClient()
	_, resp, err := client.Organizations.Get(ctx, org)
	if err == nil {
		return gh.ListReposByOrg(ctx, org, includeArchived, remoteRepoChan)
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("couldn't look up GitHub organization %q: %w", org, err)
	}

	return gh.ListReposByUser(ctx, org, includeArchived, remoteRepoChan)
}

func (gh GithubRepoProvider) ListReposByUser(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	client := gh.getClient()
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
			repos, resp, err := client.Repositories.ListByUser(ctx, org, opt)
			if err != nil {
				return fmt.Errorf("error listing repos for user %s: %w", org, err)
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
	client := gh.getClient()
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
			repos, resp, err := client.Repositories.ListByOrg(ctx, org, opt)
			if err != nil {
				return fmt.Errorf("error listing repos for org %s: %w", org, err)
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

func getNetrcPasswordForMachine(machine string) string {
	usr, err := user.Current()
	if err == nil {
		n, err := netrc.Parse(filepath.Join(usr.HomeDir, ".netrc"))
		if err == nil {
			machine := n.Machine(machine)
			if machine != nil {
				return machine.Get("password")
			}
		}
	}
	return ""
}

type GitlabRepoProvider struct {
	genericRepoProvider
	host   string
	client *gitlab.Client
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

func (gl GitlabRepoProvider) getClient() (*gitlab.Client, error) {
	if gl.client != nil {
		return gl.client, nil
	}
	gitlabToken := getNetrcPasswordForMachine(gl.host)
	options := []gitlab.ClientOptionFunc{gitlab.WithBaseURL("https://" + gl.host)}

	if logLevelFlag == "debug" {
		options = append(options, gitlab.WithCustomLogger(log.New(os.Stderr, "", log.LstdFlags)))
	}

	client, err := gitlab.NewClient(gitlabToken, options...)
	if err != nil {
		return nil, fmt.Errorf("error creating gitlab client: %w", err)
	}

	return client, nil
}

var errGitlabGroupNotFound = errors.New("GitLab group not found")

func (gl GitlabRepoProvider) ListRepos(ctx context.Context, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	client, err := gl.getClient()
	if err != nil {
		return fmt.Errorf("error creating gitlab client: %w", err)
	}

	err = gl.ListReposByOrg(ctx, client, org, includeArchived, remoteRepoChan)
	if errors.Is(err, errGitlabGroupNotFound) {
		return gl.ListReposByUser(ctx, client, org, includeArchived, remoteRepoChan)
	}

	return err
}

func (gl GitlabRepoProvider) ListReposByOrg(ctx context.Context, client *gitlab.Client, org string, includeArchived bool, remoteRepoChan chan RemoteRepo) error {
	opt := gitlab.ListGroupProjectsOptions{
		ListOptions:      defaultGitlabListOptions,
		MinAccessLevel:   gitlab.Ptr(gitlab.DeveloperPermissions),
		IncludeSubGroups: gitlab.Ptr(true),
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
		ListOptions:    defaultGitlabListOptions,
		MinAccessLevel: gitlab.Ptr(gitlab.DeveloperPermissions),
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

const gitlabPageLimit = 3

type gitlabPage struct {
	projects []*gitlab.Project
	response *gitlab.Response
}

type fetchGitlabPage func(context.Context, int) ([]*gitlab.Project, *gitlab.Response, error)

func listGitlabProjects(ctx context.Context, repos chan<- RemoteRepo, fetch fetchGitlabPage) error {
	ctx, cancel := context.WithCancelCause(ctx)
	var requests sync.WaitGroup
	defer func() {
		cancel(nil)
		requests.Wait()
	}()

	// Each request owns a buffered result slot. Consume slots in page order
	// so a slow response cannot cause unbounded read-ahead or reorder repos.
	var pending []<-chan gitlabPage
	for page, last := 1, 1; page != 0; {
		for len(pending) < gitlabPageLimit && page+len(pending) <= last {
			if err := context.Cause(ctx); err != nil {
				return err
			}
			number := page + len(pending)
			result := make(chan gitlabPage, 1)
			pending = append(pending, result)
			requests.Add(1)
			go func() {
				defer requests.Done()
				projects, resp, err := fetch(ctx, number)
				if err != nil {
					cancel(err)
					return
				}
				result <- gitlabPage{projects, resp}
			}()
		}

		var current gitlabPage
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case current = <-pending[0]:
			pending = pending[1:]
		}
		next := current.response.NextPage
		// Fail closed rather than let tidy act on a partial listing.
		last = max(last, current.response.TotalPages)
		if (next != 0 && next <= page) || (page < last && next != page+1) {
			return fmt.Errorf("inconsistent GitLab pagination after page %d (next %d)", page, next)
		}
		for _, project := range current.projects {
			if project.RepositoryAccessLevel == "disabled" {
				continue
			}
			repo := RemoteRepo{
				RepoName:      MustParseRepoName(project.WebURL),
				CloneUrl:      project.HTTPURLToRepo,
				IsArchived:    project.Archived,
				DefaultBranch: project.DefaultBranch,
			}
			select {
			case repos <- repo:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		// GitLab can omit the total. In that case only the explicit next
		// page is known to exist, and page numbers need not be contiguous.
		page, last = next, max(next, last)
	}
	return context.Cause(ctx)
}

func (gl GitlabRepoProvider) GetRepo(ctx context.Context, repoName string) (RemoteRepo, error) {
	client, err := gl.getClient()
	if err != nil {
		return RemoteRepo{}, fmt.Errorf("error creating gitlab client: %w", err)
	}

	p, _, err := client.Projects.GetProject(repoName, nil, gitlab.WithContext(ctx))
	if errors.Is(err, gitlab.ErrNotFound) {
		return RemoteRepo{}, ErrRepoNotFound
	}
	if err != nil {
		return RemoteRepo{}, fmt.Errorf("error getting project %s: %w", repoName, err)
	}

	return RemoteRepo{
		RepoName:      MustParseRepoName(p.WebURL),
		CloneUrl:      p.HTTPURLToRepo,
		IsArchived:    p.Archived,
		DefaultBranch: p.DefaultBranch,
	}, nil
}
