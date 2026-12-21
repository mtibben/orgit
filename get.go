package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

var sshLocationFormat = regexp.MustCompile(`^([^@]+@[^:]+):(.+)$`)

func getGitUrl(origGitUrlStr string) (*url.URL, error) {
	gitUrlStr := origGitUrlStr

	// normalise git URL for known git providers
	for _, provider := range knownGitProviders {
		if provider.isMatch(origGitUrlStr) {
			gitUrlStr = provider.normaliseGitURL(origGitUrlStr)
			break
		}
	}

	gitUrl, err := url.Parse(gitUrlStr)
	if err != nil {
		if sshLocationFormat.MatchString(gitUrlStr) {
			parts := sshLocationFormat.FindStringSubmatch(gitUrlStr)
			return url.Parse(fmt.Sprintf("ssh://%s/%s", parts[2], parts[3]))
		} else {
			return nil, fmt.Errorf("invalid git url '%s", origGitUrlStr)
		}
	}

	return gitUrl, nil
}

func parseArgsForGetCmd(projectUrl string) (gitUrl *url.URL, commitOrBranch string, err error) {
	arg0parts := strings.Split(projectUrl, "@")
	projectUrlStr := arg0parts[0]

	if len(arg0parts) > 1 {
		commitOrBranch = arg0parts[1]
	}

	gitUrl, err = getGitUrl(projectUrlStr)
	if err != nil {
		return nil, "", err
	}

	return gitUrl, commitOrBranch, nil
}

func newShellCmd(shCmd string) *exec.Cmd {
	return exec.Command("sh", "-c", shCmd)
}

func (c *getCmdContext) doExec(shCmd string) (string, error) {
	cmd := c.shellCommand(shCmd)
	cmd.Dir = c.workingDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("error executing '%s' in directory '%s': %w", shCmd, c.workingDir, err)
	}
	return strings.TrimSpace(string(out)), err
}

func (c *getCmdContext) echoEvalf(shCmd string, a ...any) error {
	return c.echoEval(fmt.Sprintf(shCmd, a...))
}

// Keep the end of Git's diagnostics when normal sync output is suppressed.
// A failed clone may have written many progress messages before the error.
type gitErrorOutput []byte

func (out *gitErrorOutput) Write(data []byte) (int, error) {
	const limit = 4096
	n := len(data)
	if n >= limit {
		*out = append((*out)[:0], data[n-limit:]...)
	} else {
		drop := max(0, len(*out)+n-limit)
		*out = append((*out)[drop:], data...)
	}
	return n, nil
}

func (c *getCmdContext) echoEval(shCmd string) error {
	c.cmdEchoFunc(shCmd, c.workingDir)
	cmd := c.shellCommand(shCmd)
	cmd.Dir = c.workingDir
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	var diagnostics gitErrorOutput
	if c.stderr == io.Discard {
		cmd.Stderr = &diagnostics
	}
	err := cmd.Run()
	if err != nil {
		if message := strings.TrimSpace(string(diagnostics)); message != "" {
			err = fmt.Errorf("%w: %s", err, message)
		}
		return fmt.Errorf("error executing '%s' in directory '%s': %w", shCmd, c.workingDir, err)
	}
	return nil
}

func newGetCommand() *cobra.Command {
	var update, jsonOutput bool

	var cmdGet = &cobra.Command{
		Use:   "get [flags] PROJECT_URL[@COMMIT]...",
		Short: "Clone or checkout a git repository into the workspace directory",
		Long: `Clone or checkout a git repository into the workspace directory.

If the worktree has been modified, the changes are stashed.

Arguments:
  PROJECT_URL  URL of the gitlab or github project, or a relative path to a project in the default directory
  COMMIT       A ref, commit hash, or latest for the highest stable SemVer tag.
               Defaults to the remote HEAD. Use --update for an existing checkout.
`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput {
				return getJSON(cmd.OutOrStdout(), args, update)
			}
			for _, gitUrlArg := range args {
				gitUrl, branchOrCommit, err := parseArgsForGetCmd(gitUrlArg)
				if err != nil {
					cmd.PrintErrln(err)
					os.Exit(1)
				}

				dir := getLocalDir(gitUrl)

				getCmdContext := &getCmdContext{
					shellCommand: newShellCmd,
					stdout:       os.Stdout,
					stderr:       os.Stderr,
					cmdEchoFunc:  func(cmd, dir string) { color.Cyan(" + %s", cmd) },
					workingDir:   dir,
				}
				err = getCmdContext.doGet(gitUrl, branchOrCommit, update)
				if err != nil {
					cmd.PrintErrln(err)
					os.Exit(1)
				}
			}
			return nil
		},
	}

	cmdGet.Flags().BoolVar(&update, "update", false, "Stash uncommitted changes and pull the latest changes from the remote")

	addJSONFlag(cmdGet, &jsonOutput)
	return cmdGet
}

func getJSON(out io.Writer, args []string, update bool) error {
	report := newJSONReport()
	for i, arg := range args {
		repo, ref, err := parseJSONGetArg(arg)
		if err != nil {
			report.fail("invalid_repository", "", fmt.Sprintf("Invalid repository argument %d", i+1))
			continue
		}
		dir := getLocalDir(repo)
		result := jsonRepository{Path: workspaceRelative(dir), jsonCheckout: &jsonCheckout{RequestedRef: ref}}
		c := getCmdContext{
			shellCommand: func(command string) *exec.Cmd {
				cmd := newShellCmd(command)
				cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
				return cmd
			},
			workingDir:  dir,
			stdout:      io.Discard,
			stderr:      io.Discard,
			cmdEchoFunc: func(string, string) {},
			result:      &result,
		}
		if err := c.doGet(repo, ref, update); err != nil {
			report.fail("get_failed", result.Path, "Could not get repository")
			continue
		}
		c.recordCheckout()
		report.Repositories = append(report.Repositories, result)
	}
	return report.write(out)
}

func parseJSONGetArg(arg string) (*url.URL, string, error) {
	// Git refs can contain literal percent signs and additional @ characters.
	// Only the repository portion follows URL escaping rules.
	location, ref, hasRef := strings.Cut(arg, "@")
	if location == "" || strings.Contains(arg, "?") {
		return nil, "", errInvalidRepoPath
	}
	// An @ before the first path separator could introduce a host after
	// credentials, even without a scheme. Never report that prefix as a path.
	_, hostPath, hasScheme := strings.Cut(location, "://")
	if !hasScheme {
		hostPath = strings.TrimPrefix(location, "//")
	}
	if hasRef && !strings.Contains(hostPath, "/") {
		return nil, "", errInvalidRepoPath
	}
	repo, err := getGitUrl(location)
	if err != nil || repo.User != nil {
		return nil, "", errInvalidRepoPath
	}
	return repo, ref, nil
}

func (c *getCmdContext) recordCheckout() {
	result := c.result
	if result.Action == "skipped" || result.Commit != "" {
		return
	}
	// A single local lookup covers default branches and detached HEAD.
	// An empty repository has no revision to report.
	head, err := c.refOutput("git rev-parse HEAD --symbolic-full-name HEAD")
	if err != nil {
		return
	}
	commit, branch, _ := strings.Cut(head, "\n")
	result.Commit = commit
	if result.ResolvedRef == "" {
		result.ResolvedRef = strings.TrimPrefix(branch, "refs/heads/")
		if branch == "HEAD" {
			result.ResolvedRef = result.RequestedRef
		}
	}
}

type getCmdContext struct {
	shellCommand func(string) *exec.Cmd
	workingDir   string
	stdout       io.Writer
	stderr       io.Writer
	cmdEchoFunc  func(cmd, dir string)
	result       *jsonRepository
}

func (c *getCmdContext) doGet(gitUrl *url.URL, branchOrCommit string, update bool) error {
	existing, err := dirExists(c.workingDir)
	if err != nil {
		return err
	}
	if c.result != nil {
		c.result.Action = "cloned"
		if existing {
			c.result.Action = "updated"
		}
	}
	if existing {
		gitDir, err := dirExists(filepath.Join(c.workingDir, ".git"))
		if err != nil {
			return err
		}
		if !gitDir {
			return fmt.Errorf("'%s' already exists but is not a git repository", c.workingDir)
		}
		if !update {
			if c.result != nil {
				c.result.Action = "skipped"
			}
			return nil
		}
		if c.stderr != nil {
			fmt.Fprintf(c.stderr, "In '%s'\n", c.workingDir) //nolint:errcheck // Progress on stderr is best effort.
		}
	}

	// Only get treats @latest specially. Sync can have a default branch
	// literally named "latest".
	if branchOrCommit == "latest" {
		return c.getLatest(gitUrl, existing)
	}
	if existing {
		if err := c.doUpdate(gitUrl, branchOrCommit); err != nil {
			if errors.Is(err, errNoCommits) {
				if c.result != nil {
					c.result.Action = "skipped"
				}
				return nil
			}
			return err
		}
	} else if err := c.doClone(gitUrl.String(), branchOrCommit); err != nil {
		return err
	}
	// Only the requested revision determines which submodules to initialize
	// and which commits they should use.
	if branchOrCommit != "" {
		return c.echoEval("git submodule update --init --recursive")
	}
	return nil
}

func (c *getCmdContext) findDefaultBranchNameWithSetHead() (string, error) {
	// or perhaps we need to resync?
	setHeadResult, err := c.doExec(`git remote set-head origin --auto`)
	if err != nil {
		return "", err
	}

	// regex extract the branch name from the output 'origin/HEAD set to BRANCH'
	matches := regexp.MustCompile(`origin/HEAD set to (.+)`).FindStringSubmatch(setHeadResult)
	if len(matches) != 2 {
		return "", fmt.Errorf("can't find default branch name in output '%s'", setHeadResult)
	}

	return matches[1], nil
}

var errNoCommits = fmt.Errorf("no commits")

func (c *getCmdContext) hasNoCommits() bool {
	logOut, err := c.doExec(`git log -n 1`)
	return err != nil && strings.Contains(logOut, "does not have any commits yet")
}

func (c *getCmdContext) getDefaultBranchName() (string, error) {
	defaultBranch, err1 := c.doExec(`git symbolic-ref --short refs/remotes/origin/HEAD`)
	if err1 != nil {

		if c.hasNoCommits() {
			return "", errNoCommits
		}

		var err2 error
		defaultBranch, err2 = c.findDefaultBranchNameWithSetHead()
		if err2 != nil {
			// can't find default branch name, return the original err1
			return "", err1
		}
	} else {
		defaultBranch = strings.TrimPrefix(defaultBranch, "origin/")
	}

	return defaultBranch, nil
}

func (c *getCmdContext) isDetachedHead() (bool, error) {
	out, err := c.doExec(`git rev-parse --abbrev-ref --symbolic-full-name HEAD`)
	if err != nil {
		if c.hasNoCommits() {
			return false, errNoCommits
		}
	}
	return out == "HEAD", nil
}

func (c *getCmdContext) fixRemoteConfig(gitUrl *url.URL) error {
	remoteOriginUrl, err := c.doExec(`git config --get remote.origin.url`)
	if err != nil {
		return fmt.Errorf("error getting remote origin url: %w", err)
	}
	if remoteOriginUrl != gitUrl.String() {
		err := c.echoEvalf(`git remote set-url origin %s`, shellArg(gitUrl.String()))
		if err != nil {
			return fmt.Errorf("error setting remote origin url: %w", err)
		}
	}

	return nil
}

func (c *getCmdContext) stash() error {
	err := c.echoEval(`git stash push --include-untracked --message "orgit"`)
	if err != nil {
		if c.hasNoCommits() {
			return errNoCommits
		}
		return fmt.Errorf("error stashing uncommitted changes: %w", err)
	}

	return nil
}

// Pass paths and refs as single arguments through sh, including literal quotes.
func shellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (c *getCmdContext) checkout(ref string) error {
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid checkout ref %q", ref)
	}
	// A missing ref must not be interpreted as a path to restore.
	return c.echoEvalf(`git checkout %s --`, shellArg(ref))
}

func (c *getCmdContext) checkUpdateLock() error {
	locked, err := fileExists(filepath.Join(c.workingDir, ".git", "index.lock"))
	if err != nil {
		return err
	}
	if locked {
		return fmt.Errorf("can't update '%s', another git process seems to be running in this repository: .git/index.lock exists", c.workingDir)
	}

	return nil
}

func (c *getCmdContext) doUpdate(gitUrl *url.URL, branchOrCommit string) error {
	if err := c.checkUpdateLock(); err != nil {
		return err
	}
	err := c.fixRemoteConfig(gitUrl)
	if err != nil {
		return fmt.Errorf("error fixing remote config: %w", err)
	}

	err = c.echoEvalf(`git fetch origin`)
	if err != nil {
		return fmt.Errorf("error fetching origin: %w", err)
	}

	if c.hasNoCommits() {
		return errNoCommits
	}

	if branchOrCommit == "" {
		branchOrCommit, err = c.getDefaultBranchName()
		if err != nil {
			return fmt.Errorf("error getting default branch name: %w", err)
		}
	}

	// don't want to clobber a git repo in a detached state
	isDetachedHead, err := c.isDetachedHead()
	if err != nil {
		return fmt.Errorf("error checking if HEAD is detached: %w", err)
	}
	if isDetachedHead {
		return fmt.Errorf("can't update '%s', HEAD is detached", c.workingDir)
	}

	// optimistically stash any uncommitted changes
	err = c.stash()
	if err != nil {
		return fmt.Errorf("error stashing: %w", err)
	}

	err = c.checkout(branchOrCommit)
	if err != nil {
		return fmt.Errorf("error checking out branch '%s': %w", branchOrCommit, err)
	}

	// Tags and commit IDs leave HEAD detached and have no upstream to merge.
	isDetachedHead, err = c.isDetachedHead()
	if err != nil {
		return fmt.Errorf("error checking HEAD after checkout: %w", err)
	}
	if !isDetachedHead {
		err = c.echoEvalf(`git merge --ff-only @{u}`)
		if err != nil {
			return fmt.Errorf("error fast-forwarding branch '%s': %w", branchOrCommit, err)
		}
	}
	return nil
}

func (c *getCmdContext) cloneRepo(gitUrl, options string) error {
	clone := *c
	clone.workingDir = ""
	if err := clone.echoEvalf("git clone %s -- %s %s", options, shellArg(gitUrl), shellArg(c.workingDir)); err != nil {
		return fmt.Errorf("error cloning '%s' into '%s': %w", gitUrl, c.workingDir, err)
	}
	return nil
}

func (c *getCmdContext) doClone(gitUrl, branchOrCommit string) error {
	if branchOrCommit == "" {
		return c.cloneRepo(gitUrl, "--recursive")
	}
	if err := c.cloneRepo(gitUrl, "--no-recurse-submodules"); err != nil {
		return err
	}
	return c.checkout(branchOrCommit)
}
