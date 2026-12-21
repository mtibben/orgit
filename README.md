# orgit

`orgit` is a cli tool for organising and syncing git repositories in a consistent and fast way.


## Why use `orgit`?

`orgit` streamlines cloning git repos to a consistent location, and keeping them up-to-date. It's useful for developers who work with a large number of repositories within GitHub or GitLab orgs.

`orgit`'s goals:
  * sensible defaults: you can use it immediately without any special setup or config
  * minimal config: it relies on the git CLI for all git operations, so all config that applies to git is respected
  * fast: it uses concurrency wherever possible to parallise API and git operations
  * small: a focussed feature-set, so it's easy to understand and use
  * it just works: interoperable with popular git hosting services


## How it works

`orgit` organises your git repositories in your workspace directory in a tree structure that mirrors the URL structure of the remote git repository. For example, if you have a git repository with the URL `https://github.com/my-org/my-repo`, then `orgit` will clone it into `$ORGIT_WORKSPACE/github.com/my-org/my-repo`.

There are three commands.
- `orgit get REPO_URL@COMMIT` will clone a repository using the repo's HTTP URL.
- `orgit sync ORG_URL` will recursively clone or pull all repositories using the GitHub or GitLab org, user or group URL.
- `orgit list` will list all git repositories in the workspace.

Note that `orgit` always uses:
 - `origin` as the default remote
 - `https` as the git transport. To use SSH instead, override the URL in your `.gitconfig` (see example below)

`orgit sync` starts by requesting the first three GitLab pages together. It reads up to two pages ahead, even when GitLab omits the total page count. Only pages confirmed by GitLab’s pagination headers contribute repositories. Requests beyond the end are cancelled or discarded. With `--tidy`, orgit checks up to eight local checkouts at a time for remote moves and validates the full plan before moving any files.

During `orgit sync`, the live counter tracks finished operations, including archives and failures. The final summary lists how many repositories were cloned, updated, skipped, archived or failed. Skipped repositories count toward the summary total only. Repositories excluded by `.orgitignore` and archived repositories without a local checkout are left out of both totals.

If you cancel a sync, the summary shows unfinished operations separately. Use `--log-level quiet` to suppress the summary.

With `orgit sync --tidy`, orgit checks for renamed repositories before cloning so local branches and stashes follow the checkout. It moves missing repositories and loose files to `$ORGIT_WORKSPACE/.trash` after a successful sync. An empty or fully ignored listing skips cleanup. If a move destination already exists, resolve the conflict and rerun sync.

Tidy leaves nested GitHub checkouts outside the usual `github.com/owner/repo` layout in place. Sync refuses to move or archive a main checkout with linked worktrees because moving it would break their Git links. Use `git worktree list` in the main checkout to see which worktrees are registered.

GitHub and GitLab can return 404 for a private repository even when Git can fetch it over SSH. Tidy keeps the checkout if the API lookup was anonymous. With an API token, tidy treats a 404 as a missing repository, so make sure the selected account can see all your private repositories before running `--tidy`.

## Installing

Either
 1. download the latest release from the [releases page](https://github.com/mtibben/orgit/releases), or
 2. install using your go toolchain: `go install github.com/mtibben/orgit@latest`.


## Development

For development, [install mise](https://mise.jdx.dev/getting-started.html) and review [mise.toml](mise.toml) before trusting it. You can still install orgit directly with `go install`.

```shell
mise trust
mise install
mise run check
```

`mise run check` runs the same four checks as CI in parallel. Run them individually with `mise run lint`, `mise run test`, `mise run test:race` or `mise run check:build`. Race detection writes statement coverage to `coverage.out`. The build check cross-compiles for Linux, macOS and Windows.

| Command | Purpose |
| --- | --- |
| `mise run build` | Build `./orgit` |
| `mise run install` | Build and install `~/bin/orgit` |
| `mise run fmt` | Format Go files and organize imports |
| `mise run bench` | Run benchmarks and report allocations |
| `mise run release --snapshot` | Build release binaries locally without publishing |
| `mise run release` | Create a draft GitHub release from a tag |

The release task installs its pinned GoReleaser version on demand and cleans `dist/` before building. If a lint diagnostic needs an exception, limit it to the affected line and explain why it is safe to ignore.

## Example use

```shell
export ORGIT_WORKSPACE=~/Developer/src   # Set the orgit workspace. The orgit workspace is a directory that mirrors
                                         # the remote repository URL structure.
orgit get github.com/my-org/my-project   # Clone a repo into $ORGIT_WORKSPACE/github.com/my-org/my-project
orgit sync github.com/my-org             # Clone all repos from the remote org in parallel
orgit list                               # List all local repos in the workspace
```

The first `@` separates the repository from the ref. For example, `orgit get github.com/example/project@topic/build@25%` checks out `topic/build@25%` in both text and JSON modes.

### Get the latest stable release

```shell
orgit get github.com/example/project@latest
orgit get --update github.com/example/project@latest
```

`@latest` selects the highest stable semantic version among the remote's Git tags. Both `v1.10.0` and `1.10.0` qualify. Given `v1.9.0`, `v1.10.0` and `v2.0.0-rc.1`, orgit selects `v1.10.0`. It skips prereleases and incomplete versions such as `v2` or `v2.1`. Build metadata does not affect precedence. If multiple tags have the same precedence, the alphabetically first tag wins.

The checkout has a detached HEAD. As with other `get` requests, an existing checkout stays untouched unless you pass `--update`. Before switching releases, orgit stashes tracked and untracked changes. If you make commits on a detached HEAD, create a branch for them before updating. An update from a detached HEAD requires a stable tag at that commit that still matches the remote.

If no stable version is available, orgit reports an error before cloning or stashing. Only `@latest` queries the remote for release tags. Use `@refs/tags/latest` to request a tag literally named `latest`.

### Check repository status

Use `orgit list --status` to see branches and uncommitted changes across your workspace.

```text
REPOSITORY                BRANCH                 STATUS
github.com/example/api    main                   clean
github.com/example/cli    main                   ↑2 ↓4
github.com/example/tools  detached@a1b2c3d4e5f6  1 staged
github.com/example/web    feature/ui             3 modified, 1 untracked
```

`↑2 ↓4` means the branch is two commits ahead of its upstream and four commits behind. The counts use local tracking information, so they reflect the last fetch. The command checks up to 16 repositories at once without fetching.

Combine `--status` with `--dirty` to show only repositories with staged, modified, untracked or conflicted files. A file with staged and unstaged edits counts in both categories. Commits ahead or behind alone don't make a repository dirty.

With or without `--status`, `--dirty` includes untracked files even when Git's `status.showUntrackedFiles` is set to `no`. Git's ignore rules still apply.

Use `--archived` to inspect archived repositories or `--full-path` to print absolute paths. For scripts, omit `--tree` and `--status` to get one path per line. If a status check fails, orgit prints the other results, reports the error on stderr and exits with a nonzero status.

### Browse the workspace as a tree

`orgit list --tree` groups local checkouts by host, organisation and subgroup. It uses the same workspace scan as `orgit list` and runs no Git commands by itself.

```text
github.com
├── example
│   ├── api
│   └── cli
└── tools
    └── utilities
gitlab.com
└── example
    ├── infrastructure
    │   ├── build
    │   └── deploy
    └── website
```

Add `--status` for branch and change details beside each repository. Use `--dirty` to hide clean repositories and groups with no matches. Both options share the same 16 workers, even when combined.

```shell
orgit list --tree --status --dirty
orgit list --tree --archived --full-path
```

With `--tree --full-path`, the absolute workspace path appears once at the top. With `--archived`, the tree starts in the archive directory.

### JSON output

Use `--json` with `list`, `get` or `sync` to write one JSON document to stdout. Each document includes `repositories` and `errors` arrays, even when empty. Check the exit code **and** read the document. A failed operation exits with code 1 and keeps any successful results. Interrupting sync once exits with code 130 after reporting progress so far.

```shell
orgit list --status --json | jq -r '.repositories[] | select(.dirty) | .path'
orgit get github.com/example/project@latest --json
orgit sync github.com/example --json
```

`list --json` returns paths in sorted order without running Git. Add `--status` for branch and change counts, or `--dirty` to filter the results. Paths are relative to the workspace (or the archive with `--archived`) unless you use `--full-path`. You can't combine `--tree` and `--json`.

```json
{"repositories":[{"path":"github.com/example/project","branch":"main","dirty":true,"ahead":2,"behind":0,"staged":1,"modified":3,"untracked":0,"conflicted":0}],"errors":[]}
```

`get --json` processes every argument in order, even after a failure. Each success reports `cloned`, `updated` or `skipped`, plus the requested ref if supplied. A skipped checkout stays untouched. Only completed checkouts with a revision include `resolved_ref` and `commit`.

Use Git's credential helpers for authentication. JSON mode rejects credentials and query strings in repository URLs. To distinguish refs from credentials, include a slash in the repository path before `@`, as in `github.com/example/project@main` or `./project@main`. Git refs such as `progress-50%` are read literally.

```json
{"repositories":[{"path":"github.com/example/project","action":"cloned","requested_ref":"latest","resolved_ref":"v1.4.2","commit":"a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"}],"errors":[]}
```

`sync --json` reports `complete`, `incomplete` or `cancelled`. It suppresses progress and debug logging. Completed operations appear in path order. Unfinished work counts toward the summary only. When `--tidy` moves files or repositories, a `moves` array records each completed move with `action` (`moved` or `trashed`), `from` and `to` relative to the workspace.

```json
{"status":"incomplete","summary":{"total":2,"cloned":0,"updated":1,"skipped":0,"archived":0,"failed":1,"unfinished":0},"repositories":[{"path":"github.com/example/api","action":"updated"},{"path":"github.com/example/web","action":"failed"}],"errors":[{"code":"repository_failed","path":"github.com/example/web","message":"Could not sync repository"}]}
```

Use `errors[].code` for automation. Errors include a short message and a repository path when available. Raw Git diagnostics and API responses can contain credentials, so JSON omits them.

If orgit cannot determine the workspace, it reports `workspace_unavailable`. Set `ORGIT_WORKSPACE` explicitly when running without a home directory. If sync reports `ignore_read_failed`, check that `.orgitignore` is readable and that any symlink points to an existing file.

## Configuration

- `ORGIT_WORKSPACE` can be set to a directory where you want to store your git repositories. By default it will use `~/orgit`
- `GITLAB_HOSTS` can be set to a comma separated list of custom GitLab hosts
- `$ORGIT_WORKSPACE/.orgitignore` is optional. It uses `.gitignore` syntax and applies to local and remote repositories. If the file exists but cannot be read, sync stops before listing repositories or changing the workspace.

### Authentication

`orgit sync` queries the hosting service's API to discover repositories. If you're already signed in with the [GitHub CLI](https://cli.github.com/manual/gh_auth_token) or [GitLab CLI](https://docs.gitlab.com/cli/auth/login/), orgit can reuse that login. It checks these sources in order, once per sync.

| Priority | GitHub | GitLab |
| --- | --- | --- |
| 1. Environment | `GH_TOKEN`, then `GITHUB_TOKEN` | `GITLAB_TOKEN`, then `GLAB_TOKEN`, then `GITLAB_ACCESS_TOKEN` |
| 2. `~/.netrc` | `api.github.com` | Exact GitLab host |
| 3. Saved CLI login | `gh` for `github.com` | `glab` Git credential helper for the requested host |
| 4. Anonymous | Public repositories | Public repositories |

If the API rejects a token, sync reports the error without switching accounts. Authenticated GitLab sync keeps the existing minimum Developer access requirement.

GitLab environment tokens apply to `gitlab.com` by default. For a self-hosted instance, add its hostname to `GITLAB_HOSTS` and set `GITLAB_HOST` to the server that owns the token. With `GITLAB_TOKEN` supplied by your CI secret store, run

```shell
GITLAB_HOSTS=git.example.org GITLAB_HOST=git.example.org orgit sync git.example.org/team
```

orgit also recognizes `GITLAB_URI` and `GL_HOST`. Each setting accepts a hostname or HTTPS URL, including an optional port. If the settings conflict, are invalid, or identify a different server, orgit skips the environment token and checks the next credential source.

To use `~/.netrc`, put the API token in the password field for the relevant host.

```text
machine api.github.com
  login PRIVATE-TOKEN
  password <YOUR-GITHUB-PERSONAL-ACCESS-TOKEN>

machine gitlab.com
  login PRIVATE-TOKEN
  password <YOUR-GITLAB-PERSONAL-ACCESS-TOKEN>
```

Git handles authentication for clones and fetches separately. On macOS and Linux, `orgit sync` runs Git jobs in parallel without a terminal. Configure an HTTPS credential helper or load your SSH key into an agent before syncing. For a new SSH host, run `git ls-remote <repository-url>` in your terminal to verify the host key.

## Tips

A useful shell alias for changing directory to a repo using `fzf`
```shell
alias gcd="cd \$(orgit list --full-path | fzf) && pwd"
```

Using shell autocompletion is useful, install it in your shell with `orgit completion`

If you wish to use SSH transport instead of HTTPS, you can override the URL in your `.gitconfig` file. For example:
```ini
[url "git@github.com:"]
	insteadOf = https://github.com/
[url "git@gitlab.com:"]
	insteadOf = https://gitlab.com/
```


## TODO wanted features for v1
 - ~ignorefile like .gitignore~ done
 - ~Ctrl-C to cancel sync~ done
 - ~releases~ done
 - ~graceful shutdown~ done
 - ~fix error stats on graceful shutdown. Race condition, need to synchronise cancel and progress printer~
 - ~--tidy: - find directories not part of remote~
 - ~handle moved repos~
 - ~reuse moved checkouts before cloning~ done
 - ~report skipped repositories separately in sync statistics~ done
 - ~list --status~ done
 - ~list --tree~ done
 - ~reuse existing OAuth logins through the GitHub and GitLab CLIs~ done
 - ~`@latest` = the tag with the highest stable semantic version~ done
 - better tests

## Prior art and inspiration
 - https://gerrit.googlesource.com/git-repo
 - https://github.com/gabrie30/ghorg
 - https://github.com/x-motemen/ghq
 - https://gitslave.sourceforge.net/
 - https://github.com/orf/git-workspace
 - https://luke_titley.gitlab.io/git-poly/
 - https://github.com/grdl/git-get
 - https://github.com/fboender/multi-git-status
