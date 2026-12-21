package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/sourcegraph/conc/pool"
	"github.com/spf13/cobra"
)

var logLevelFlag = "info"

const archiveDir = ".archive"
const trashDir = ".trash"

func newSyncCommand() *cobra.Command {
	var jsonOutput bool
	noCloneFlag := false
	noUpdateFlag := false
	noArchiveFlag := false
	tidyFlag := false

	var cmdSync = &cobra.Command{
		Use:   "sync [flags] ORG_URL",
		Args:  cobra.ExactArgs(1),
		Short: `Clone and update all repos from a GitHub/GitLab user/org/group`,
		Long: `Syncing will:
 1. clone all repositories from a GitHub/GitLab user/org/group
 2. update local repos by stashing uncommitted changes and switching to origin HEAD
 3. archive local repos that have been archived remotely by moving them to $ORGIT_WORKSPACE/.archive
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Sync reports its own errors, including cancellation and JSON output.
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			orgUrlArg := args[0]
			if jsonOutput {
				// The API client's debug logger also reads this flag.
				defer func(level string) { logLevelFlag = level }(logLevelFlag)
				logLevelFlag = "quiet"
			}
			logger := newProgressLogger(logLevelFlag)
			if jsonOutput {
				logger.report = newJSONReport()
			}
			err := runUntilInterrupted(cmd.Context(), logger, func(ctx context.Context) error {
				return doSync(ctx, orgUrlArg, !noCloneFlag, !noUpdateFlag, !noArchiveFlag, tidyFlag, logger)
			})
			if jsonOutput {
				logger.report.finishSync(logger.workspace, logger.stats, err)
				writeErr := logger.report.write(cmd.OutOrStdout())
				if errors.Is(err, context.Canceled) {
					return context.Canceled
				}
				return writeErr
			}
			if errors.Is(err, context.Canceled) {
				if !logger.logInfo {
					cmd.PrintErrln("Sync cancelled.")
				}
			} else if err != nil {
				cmd.PrintErrln(err)
			}
			return err
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) != 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			workspace, err := getWorkspaceDir()
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			return []string{workspace}, cobra.ShellCompDirectiveFilterDirs
		},
	}

	cmdSync.Flags().BoolVar(&noCloneFlag, "no-clone", false, "Don't clone repos")
	cmdSync.Flags().BoolVar(&noUpdateFlag, "no-update", false, "Don't update repos")
	cmdSync.Flags().BoolVar(&noArchiveFlag, "no-archive", false, "Don't archive repos to $ORGIT_WORSPACE/.archive")
	cmdSync.Flags().BoolVar(&tidyFlag, "tidy", false, "Reuse renamed checkouts and move missing repos and loose files to $ORGIT_WORKSPACE/.trash after sync")
	cmdSync.Flags().StringVar(&logLevelFlag, "log-level", "info", "Set the log level (debug, verbose, info, quiet)")

	addJSONFlag(cmdSync, &jsonOutput)
	return cmdSync
}

func runUntilInterrupted(ctx context.Context, logger *progressLogger, run func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()

	start := time.Now()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-signals:
			signal.Stop(signals)
			logger.info("Aborting sync... Press Ctrl-C again to exit immediately.")
			cancel()
			<-done //nolint:errcheck // Wait for cleanup. The interrupt determines the exit code.
			return context.Canceled
		case <-ticker.C:
			logger.reportActivity(time.Since(start))
		}
	}
}

func prepareSyncWorkspace(logger *progressLogger) (syncWorkspace, error) {
	root, err := getWorkspaceDir()
	if err != nil {
		if logger.report != nil {
			logger.report.fail("workspace_unavailable", "", workspaceHint)
		}
		return syncWorkspace{}, err
	}
	ignore, err := getIgnorePatterns(root)
	if err != nil {
		if logger.report != nil {
			logger.report.fail("ignore_read_failed", "", "Could not read .orgitignore")
		}
		return syncWorkspace{}, err
	}
	logger.workspace = root
	return syncWorkspace{root: root, ignore: ignore}, nil
}

func doSync(ctx context.Context, orgUrlStr string, clone, update, archive, tidy bool, logger *progressLogger) error {
	repoPath, err := parseNamespace(orgUrlStr)
	if err != nil {
		return err
	}
	ws, err := prepareSyncWorkspace(logger)
	if err != nil {
		return err
	}
	provider, err := repoProviderFor(ctx, repoPath.String())
	if err != nil {
		return err
	}

	listing := fmt.Sprintf("Listing repositories from %s", repoPath)
	logger.setActivity(listing)
	logger.info(fmt.Sprintf("%s (syncing to %s)", listing, filepath.Join(ws.root, repoPath.String())))
	workers := newSyncReposWorkerPool(ctx, ws, clone, update, archive, logger)
	pending, listErr := workers.discover(ctx, provider, repoPath, tidy)

	var plan tidyPlan
	if listErr != nil {
		if logger.report != nil && ctx.Err() == nil {
			logger.report.fail("discovery_failed", "", "Could not list remote repositories")
		}
		listErr = fmt.Errorf("couldn't list repos for '%s': %w", orgUrlStr, listErr)
	} else if tidy && ctx.Err() == nil {
		logger.setActivity("Checking the workspace for moved repositories")
		plan, err = planTidy(ctx, repoPath, pending, provider, ws, logger)
		if err == nil {
			err = applyMoves(ctx, ws.root, plan.renames, logger)
		}
		if err != nil && logger.report != nil && ctx.Err() == nil {
			logger.report.fail("tidy_failed", "", "Could not prepare workspace or move repositories")
		}
		if err == nil {
			workers.submitBatch(ctx, pending)
		}
	}

	logger.setActivity("Waiting for repository operations")
	err = errors.Join(listErr, err, workers.wait())
	if err == nil && ctx.Err() == nil && len(plan.trash) > 0 {
		logger.setActivity("Tidying the workspace")
		err = applyMoves(ctx, ws.root, plan.trash, logger)
		if err != nil && logger.report != nil && ctx.Err() == nil {
			logger.report.fail("tidy_failed", "", "Could not move obsolete paths to trash")
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	switch {
	case errors.Is(err, context.Canceled):
		logger.endProgressLine("cancelled")
	case err != nil:
		logger.endProgressLine("incomplete")
	default:
		logger.endProgressLine("complete")
	}
	return err
}

type syncReposWorkerPool struct {
	workerPool     *pool.ContextPool
	progressWriter *progressLogger
	cloneRepos     bool
	updateRepos    bool
	archiveRepos   bool
	archiveErr     error // Only the submitting goroutine checks archive sources.
	workspace      syncWorkspace
}

const syncWorkerPoolSize = 100
const remoteReposChannelSize = syncWorkerPoolSize * 20 // buffer 20 repos per worker

func newSyncReposWorkerPool(ctx context.Context, ws syncWorkspace, clone, update, archive bool, progressWriter *progressLogger) *syncReposWorkerPool {
	return &syncReposWorkerPool{
		workerPool:     pool.New().WithMaxGoroutines(syncWorkerPoolSize).WithContext(ctx),
		cloneRepos:     clone,
		updateRepos:    update,
		archiveRepos:   archive,
		progressWriter: progressWriter,
		workspace:      ws,
	}
}

// Parse once before planning moves. A bad listing must never trigger tidy.
type syncTarget struct {
	remoteRepo
	gitURL *url.URL
}

func (r remoteRepo) target() (syncTarget, error) {
	u, err := url.Parse(r.cloneURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.Hostname() == "." || u.Hostname() == ".." {
		return syncTarget{}, errors.New("provider returned an invalid repository clone URL")
	}
	// Validate the decoded path before filepath.Join can clean away a
	// parent component or collapse a missing project into the host directory.
	project := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if project == "." || !fs.ValidPath(project) || strings.ContainsAny(project, "\\\x00") {
		return syncTarget{}, errors.New("provider returned an invalid path in a repository clone URL")
	}
	return syncTarget{remoteRepo: r, gitURL: u}, nil
}

func (p *syncReposWorkerPool) skipArchive(r syncTarget) bool {
	if !r.isArchived {
		return false
	}
	dir := checkoutDir(p.workspace.root, r.gitURL)
	exists, err := dirExists(dir)
	if err != nil {
		p.progressWriter.addTotalToProgress(1)
		p.progressWriter.eventSyncedRepoError(dir, err)
		p.archiveErr = errors.Join(p.archiveErr, err)
		return true
	}
	return !exists
}

func (p *syncReposWorkerPool) discover(ctx context.Context, provider repoProvider, group repoName, tidy bool) ([]syncTarget, error) {
	repos := make(chan remoteRepo, remoteReposChannelSize)
	var listErr error
	go func() {
		listErr = provider.listRepos(ctx, group.path, p.archiveRepos, repos)
		close(repos)
	}()

	// Normal sync streams work as pages arrive. Tidy needs the whole listing
	// before it can tell whether a missing checkout is actually a rename.
	var pending []syncTarget
	var targetErr error
	for repo := range repos {
		if ctx.Err() != nil {
			continue
		}
		target, parseErr := repo.target()
		if parseErr != nil {
			targetErr = parseErr
			continue
		}
		if p.canIgnore(target) {
			continue
		}
		if tidy {
			pending = append(pending, target)
		} else {
			p.submit(target)
		}
	}
	return pending, errors.Join(listErr, targetErr)
}

// A rename can bring an archived checkout into place. Count the full batch
// after moves and before enqueue can block on a busy worker pool.
func (p *syncReposWorkerPool) submitBatch(ctx context.Context, pending []syncTarget) {
	pending = slices.DeleteFunc(pending, p.skipArchive)
	p.progressWriter.addTotalToProgress(len(pending))
	for _, repo := range pending {
		if ctx.Err() != nil {
			return
		}
		p.enqueue(repo)
	}
}

// Streaming sync discovers and counts one repository at a time.
func (p *syncReposWorkerPool) submit(r syncTarget) {
	if p.skipArchive(r) {
		return
	}
	p.progressWriter.addTotalToProgress(1)
	p.enqueue(r)
}

func (p *syncReposWorkerPool) enqueue(r syncTarget) {
	p.workerPool.Go(func(ctx context.Context) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		localDir := checkoutDir(p.workspace.root, r.gitURL)
		if err := p.doWork(ctx, r, localDir); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.progressWriter.eventSyncedRepoError(localDir, err)
			return fmt.Errorf("error doing work: %w", err)
		}
		return nil
	})
}

type remoteRepo struct {
	name          repoName
	cloneURL      string
	isArchived    bool
	defaultBranch string
}

func (p *syncReposWorkerPool) wait() error {
	err := errors.Join(p.archiveErr, p.workerPool.Wait())
	if err != nil {
		return fmt.Errorf("couldn't sync all repos: %w", err)
	}
	return nil
}

func (p *syncReposWorkerPool) canIgnore(r syncTarget) bool {
	name := r.gitURL.Host + "/" + strings.TrimSuffix(strings.Trim(r.gitURL.EscapedPath(), "/"), ".git")
	return p.workspace.ignore.dirs.MatchesPath(name)
}

func (p *syncReposWorkerPool) doWork(ctx context.Context, r syncTarget, localDir string) error {
	if r.isArchived {
		if !p.archiveRepos {
			p.progressWriter.eventSkippedRepo(localDir)
			return nil
		}
		if err := p.archive(localDir); err != nil {
			return fmt.Errorf("couldn't archive '%s': %w", localDir, err)
		}
		p.progressWriter.eventArchivedRepo(localDir)
		return nil
	}

	c := getCmdContext{
		gitCommand:  func(dir string, args ...string) *exec.Cmd { return syncGitCommand(ctx, dir, args...) },
		stdout:      p.progressWriter.writerFor(localDir),
		stderr:      p.progressWriter.writerFor(localDir),
		cmdEchoFunc: p.progressWriter.eventExecCmd,
		workingDir:  localDir,
	}
	existing, err := dirExists(localDir)
	if err != nil {
		return err
	}
	if existing {
		if p.updateRepos {
			err := c.doUpdate(r.gitURL, r.defaultBranch)
			if errors.Is(err, errNoCommits) {
				p.progressWriter.eventSkippedRepo(localDir)
				return nil
			}
			if err != nil {
				return fmt.Errorf("error updating: %w", err)
			}
			p.progressWriter.eventUpdatedRepo(localDir)
		} else {
			p.progressWriter.eventSkippedRepo(localDir)
		}
	} else {
		if p.cloneRepos {
			err := c.doClone(r.gitURL.String(), "")
			if err != nil {
				return fmt.Errorf("error cloning: %w", err)
			}
			p.progressWriter.eventClonedRepo(localDir)
		} else {
			p.progressWriter.eventSkippedRepo(localDir)
		}
	}

	return nil
}

func (p *syncReposWorkerPool) archive(localDir string) error {
	if err := checkLinkedWorktrees(localDir); err != nil {
		return err
	}
	rel, err := filepath.Rel(p.workspace.root, localDir)
	if err != nil {
		return fmt.Errorf("couldn't get relative path for '%s': %w", localDir, err)
	}
	newArchivedDir := filepath.Join(p.workspace.root, archiveDir, rel)
	if exists, err := dirExists(newArchivedDir); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("can't archive '%s', dir '%s' already exists", localDir, newArchivedDir)
	}

	parentDir := filepath.Dir(newArchivedDir)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return fmt.Errorf("couldn't create parent dir '%s': %w", parentDir, err)
	}

	err = os.Rename(localDir, newArchivedDir)
	if err != nil {
		return fmt.Errorf("couldn't move '%s' to '%s': %w", localDir, newArchivedDir, err)
	}

	p.progressWriter.info(fmt.Sprintf("Archived '%s' to '%s'", localDir, newArchivedDir))
	return nil
}
