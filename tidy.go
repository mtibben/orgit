package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sourcegraph/conc/pool"
)

const tidyLookupLimit = 8

type tidyLookup struct {
	name, target string
	err          error
}

type workspaceMove struct {
	from, to string // slash-separated paths relative to the workspace
}

type tidyPlan struct {
	renames []workspaceMove
	trash   []workspaceMove
}

// Repository roots are opaque to tidy. Their ancestors must stay in place,
// but can contain other checkouts or loose files that need attention.
type tidyPaths struct {
	roots, parents map[string]bool
}

func (p tidyPaths) protect(name string) {
	p.roots[name] = true
	for dir := path.Dir(name); dir != "." && !p.parents[dir]; dir = path.Dir(dir) {
		p.parents[dir] = true
	}
}

func (p tidyPaths) contains(name string) bool {
	for ; name != "."; name = path.Dir(name) {
		if p.roots[name] {
			return true
		}
	}
	return false
}

func planTidy(ctx context.Context, group repoName, repos []remoteRepo, provider repoProvider, ignored ignorePatterns, logger *progressLogger) (tidyPlan, error) {
	var plan tidyPlan
	root := group.String()
	keep := tidyPaths{roots: make(map[string]bool), parents: make(map[string]bool)}
	for _, repo := range repos {
		keep.protect(repo.name.String())
	}
	if !keep.parents[root] {
		logger.info(fmt.Sprintf("Skipping tidy: no repositories listed under %s", root))
		return plan, nil
	}

	if err := checkWorkspacePath(root); err != nil {
		return plan, err
	}
	workspace := os.DirFS(getWorkspaceDir())
	if _, err := fs.Stat(workspace, root); errors.Is(err, fs.ErrNotExist) {
		return plan, nil // first sync
	} else if err != nil {
		return plan, err
	}

	// Search even apparently obsolete subgroups for nested repositories.
	// Delay deciding which directories can move until every lookup succeeds.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := pool.New().WithMaxGoroutines(tidyLookupLimit)
	var lookups []*tidyLookup
	var candidates []string
	err := fs.WalkDir(workspace, root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if keep.roots[name] || keep.parents[name] {
				return fmt.Errorf("refusing to sync through symlink %q", name)
			}
			keep.protect(name)
			return nil
		}
		if !entry.IsDir() {
			if ignored.files.MatchesPath(name) {
				keep.protect(name)
			} else if name != root {
				candidates = append(candidates, name)
			}
			return nil
		}
		if keep.roots[name] || ignored.dirs.MatchesPath(name) || slices.Contains(ignoreDirs, entry.Name()) {
			keep.protect(name)
			return fs.SkipDir
		}

		dir := filepath.Join(getWorkspaceDir(), name)
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if errors.Is(err, fs.ErrNotExist) {
			if name != root {
				candidates = append(candidates, name)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if name == root || keep.parents[name] {
			return fmt.Errorf("cannot tidy inside an existing repository at %q", name)
		}
		if !info.IsDir() {
			// A linked worktree has a .git file. Moving it would break its links.
			keep.protect(name)
			return fs.SkipDir
		}

		// Keep the candidate in walk order, including when it is missing.
		// Only the walk and the ordered pass below mutate the plan.
		candidates = append(candidates, name)
		lookup := &tidyLookup{name: name}
		lookups = append(lookups, lookup)
		workers.Go(func() {
			if ctx.Err() != nil {
				return
			}
			lookup.target, lookup.err = lookupMove(ctx, provider, name)
			if err := lookup.err; err != nil && !errors.Is(err, errRepoNotFound) &&
				!errors.Is(err, errRepoVisibilityUnknown) && !errors.Is(err, errInvalidRepoPath) {
				cancel(err)
			}
		})
		return fs.SkipDir
	})
	if err != nil {
		cancel(err)
	}
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return tidyPlan{}, fmt.Errorf("couldn't inspect %q: %w", root, err)
	}

	for _, lookup := range lookups {
		name, target := lookup.name, lookup.target
		if errors.Is(lookup.err, errRepoVisibilityUnknown) {
			logger.info(fmt.Sprintf("Keeping %q: %v", name, errRepoVisibilityUnknown))
		}
		if errors.Is(lookup.err, errRepoNotFound) {
			// Check before collapsing a missing checkout into its parent.
			if err := checkLinkedWorktrees(filepath.Join(getWorkspaceDir(), name)); err != nil {
				return tidyPlan{}, err
			}
			continue
		}
		keep.protect(name)
		if lookup.err == nil && name != target && !ignored.dirs.MatchesPath(target) {
			if err := checkLinkedWorktrees(filepath.Join(getWorkspaceDir(), name)); err != nil {
				return tidyPlan{}, err
			}
			keep.protect(target)
			plan.renames = append(plan.renames, workspaceMove{name, target})
		}
	}

	// WalkDir visits parents first. Move an obsolete subtree only once.
	var last string
	for _, name := range candidates {
		if keep.parents[name] || keep.contains(name) || strings.HasPrefix(name, last+"/") {
			continue
		}
		plan.trash = append(plan.trash, workspaceMove{name, path.Join(trashDir, name)})
		last = name
	}
	return plan, plan.validate(ctx)
}

// Linked worktrees point back to the main checkout's .git/worktrees
// directory. A filesystem rename would leave those links dangling.
func checkLinkedWorktrees(dir string) error {
	entries, err := os.ReadDir(filepath.Join(dir, ".git", "worktrees"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot check linked worktrees for %q: %w", dir, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("cannot move %q with linked worktrees", dir)
	}
	return nil
}

func lookupMove(ctx context.Context, provider repoProvider, name string) (string, error) {
	local, err := parseRepoName(name)
	if err != nil {
		return "", err
	}
	remote, err := provider.getRepo(ctx, local.path)
	if err != nil {
		return "", fmt.Errorf("couldn't look up %q: %w", name, err)
	}
	target := remote.name
	if target.host != local.host || !fs.ValidPath(target.path) || target.path == "." {
		return "", fmt.Errorf("invalid move destination for %q: %q", name, target)
	}
	return target.String(), nil
}

// Check the whole plan before moving the first checkout. An existing
// destination or two old names for the same project require manual resolution.
func (plan tidyPlan) validate(ctx context.Context) error {
	claimed := make(map[string]string, len(plan.renames)+len(plan.trash))
	batches := [][]workspaceMove{plan.renames, plan.trash}
	for _, moves := range batches {
		for _, move := range moves {
			if err := ctx.Err(); err != nil {
				return err
			}
			if previous, exists := claimed[move.to]; exists {
				return fmt.Errorf("cannot move both %q and %q to %q", previous, move.from, move.to)
			}
			claimed[move.to] = move.from
		}
	}
	for _, moves := range batches {
		for _, move := range moves {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := move.checkDestination(claimed); err != nil {
				return err
			}
		}
	}
	return nil
}

func (move workspaceMove) checkDestination(claimed map[string]string) error {
	if err := checkWorkspacePath(move.to); err != nil {
		return err
	}
	workspace := getWorkspaceDir()
	// Concurrent lookups can reveal a destination after the walk has
	// already passed its parent. Check both repositories and worktrees
	// before approving the plan and again immediately before the rename.
	if !strings.HasPrefix(move.to, trashDir+"/") {
		for parent := path.Dir(move.to); parent != "."; parent = path.Dir(parent) {
			if _, exists := claimed[parent]; exists {
				return fmt.Errorf("cannot move %q inside another planned checkout at %q", move.from, parent)
			}
			_, err := os.Lstat(filepath.Join(workspace, parent, ".git"))
			if err == nil {
				return fmt.Errorf("cannot move %q inside an existing repository at %q", move.from, parent)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	dst, err := os.Lstat(filepath.Join(workspace, move.to))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if move.isCaseOnlyRename(dst) {
		return nil
	}
	return fmt.Errorf("cannot move %q: %q already exists", move.from, move.to)
}

// On case-insensitive volumes the new spelling already resolves to the source.
// Let Rename update the directory entry only when both paths name that checkout.
func (move workspaceMove) isCaseOnlyRename(dst fs.FileInfo) bool {
	if !dst.IsDir() || move.from == move.to || !strings.EqualFold(move.from, move.to) {
		return false
	}
	src, err := os.Lstat(filepath.Join(getWorkspaceDir(), move.from))
	return err == nil && os.SameFile(src, dst)
}

// A symlink below the workspace can redirect a walk or move outside it.
func checkWorkspacePath(name string) error {
	if !fs.ValidPath(name) || !filepath.IsLocal(name) || name == "." {
		return fmt.Errorf("invalid workspace path %q", name)
	}
	dir := getWorkspaceDir()
	for _, component := range strings.Split(name, "/") {
		dir = filepath.Join(dir, component)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to follow symlink %q", dir)
		}
	}
	return nil
}

func applyMoves(ctx context.Context, moves []workspaceMove, logger *progressLogger) error {
	for _, move := range moves {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkWorkspacePath(move.from); err != nil {
			return err
		}
		// A destination can appear while Git jobs are running.
		if err := move.checkDestination(nil); err != nil {
			return err
		}
		src := filepath.Join(getWorkspaceDir(), move.from)
		dst := filepath.Join(getWorkspaceDir(), move.to)
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return fmt.Errorf("couldn't create parent for %q: %w", dst, err)
		}
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("couldn't move %q to %q: %w", src, dst, err)
		}
		if logger.report != nil {
			action := "moved"
			if strings.HasPrefix(move.to, trashDir+"/") {
				action = "trashed"
			}
			logger.report.Moves = append(logger.report.Moves, jsonMove{action, move.from, move.to})
		} else {
			logger.info(fmt.Sprintf("Moved '%s' to '%s'", src, dst))
		}
	}
	return nil
}
