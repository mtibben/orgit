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

func planTidy(ctx context.Context, group repoName, repos []syncTarget, provider repoProvider, ws syncWorkspace, logger *progressLogger) (tidyPlan, error) {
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

	if err := checkWorkspacePath(ws.root, root); err != nil {
		return plan, err
	}
	workspace := os.DirFS(ws.root)
	if _, err := fs.Stat(workspace, root); errors.Is(err, fs.ErrNotExist) {
		return plan, nil // first sync
	} else if err != nil {
		return plan, err
	}

	scan := tidyScan{root: root, keep: keep, workspace: ws}
	if err := scan.walk(ctx, workspace, provider); err != nil {
		return plan, fmt.Errorf("couldn't inspect %q: %w", root, err)
	}

	for _, lookup := range scan.lookups {
		name, target := lookup.name, lookup.target
		if errors.Is(lookup.err, errRepoVisibilityUnknown) {
			logger.info(fmt.Sprintf("Keeping %q: %v", name, errRepoVisibilityUnknown))
		}
		if errors.Is(lookup.err, errRepoNotFound) {
			// Check before collapsing a missing checkout into its parent.
			if err := checkLinkedWorktrees(filepath.Join(ws.root, name)); err != nil {
				return tidyPlan{}, err
			}
			continue
		}
		keep.protect(name)
		if lookup.err == nil && name != target && !ws.ignore.dirs.MatchesPath(target) {
			if err := checkLinkedWorktrees(filepath.Join(ws.root, name)); err != nil {
				return tidyPlan{}, err
			}
			keep.protect(target)
			plan.renames = append(plan.renames, workspaceMove{name, target})
		}
	}

	// WalkDir visits parents first. Move an obsolete subtree only once.
	var last string
	for _, name := range scan.candidates {
		if keep.parents[name] || keep.contains(name) || strings.HasPrefix(name, last+"/") {
			continue
		}
		plan.trash = append(plan.trash, workspaceMove{name, path.Join(trashDir, name)})
		last = name
	}
	return plan, plan.validate(ctx, ws.root)
}

// Keep candidates and lookup results in walk order. Only the walker writes
// the slices, and each worker fills one result before planning begins.
type tidyScan struct {
	root       string
	keep       tidyPaths
	workspace  syncWorkspace
	candidates []string
	lookups    []*tidyLookup
}

func (scan *tidyScan) walk(ctx context.Context, workspace fs.FS, provider repoProvider) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := pool.New().WithMaxGoroutines(tidyLookupLimit)
	schedule := func(name string) {
		lookup := &tidyLookup{name: name}
		scan.lookups = append(scan.lookups, lookup)
		workers.Go(func() {
			if ctx.Err() != nil {
				return
			}
			lookup.target, lookup.err = lookupMove(ctx, provider, lookup.name)
			if err := lookup.err; err != nil && !errors.Is(err, errRepoNotFound) &&
				!errors.Is(err, errRepoVisibilityUnknown) && !errors.Is(err, errInvalidRepoPath) {
				cancel(err)
			}
		})
	}
	err := fs.WalkDir(workspace, scan.root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return scan.visit(name, entry, schedule)
	})
	if err != nil {
		cancel(err)
	}
	workers.Wait()
	return context.Cause(ctx)
}

// Search even apparently obsolete subgroups for nested repositories.
// Delay deciding which directories can move until every lookup succeeds.
func (scan *tidyScan) visit(name string, entry fs.DirEntry, schedule func(string)) error {
	if entry.Type()&fs.ModeSymlink != 0 {
		if scan.keep.roots[name] || scan.keep.parents[name] {
			return fmt.Errorf("refusing to sync through symlink %q", name)
		}
		scan.keep.protect(name)
		return nil
	}
	if !entry.IsDir() {
		if scan.workspace.ignore.files.MatchesPath(name) {
			scan.keep.protect(name)
		} else if name != scan.root {
			scan.candidates = append(scan.candidates, name)
		}
		return nil
	}
	if scan.keep.roots[name] || scan.workspace.ignore.dirs.MatchesPath(name) || slices.Contains(ignoreDirs, entry.Name()) {
		scan.keep.protect(name)
		return fs.SkipDir
	}

	info, err := os.Lstat(filepath.Join(scan.workspace.root, name, ".git"))
	if errors.Is(err, fs.ErrNotExist) {
		if name != scan.root {
			scan.candidates = append(scan.candidates, name)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if name == scan.root || scan.keep.parents[name] {
		return fmt.Errorf("cannot tidy inside an existing repository at %q", name)
	}
	if !info.IsDir() {
		// A linked worktree has a .git file. Moving it would break its links.
		scan.keep.protect(name)
		return fs.SkipDir
	}

	scan.candidates = append(scan.candidates, name)
	schedule(name)
	return fs.SkipDir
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
func (plan tidyPlan) validate(ctx context.Context, workspace string) error {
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
			if err := move.checkDestination(workspace, claimed); err != nil {
				return err
			}
		}
	}
	return nil
}

func (move workspaceMove) checkDestination(workspace string, claimed map[string]string) error {
	if err := checkWorkspacePath(workspace, move.to); err != nil {
		return err
	}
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
	if move.isCaseOnlyRename(workspace, dst) {
		return nil
	}
	return fmt.Errorf("cannot move %q: %q already exists", move.from, move.to)
}

// On case-insensitive volumes the new spelling already resolves to the source.
// Let Rename update the directory entry only when both paths name that checkout.
func (move workspaceMove) isCaseOnlyRename(workspace string, dst fs.FileInfo) bool {
	if !dst.IsDir() || move.from == move.to || !strings.EqualFold(move.from, move.to) {
		return false
	}
	src, err := os.Lstat(filepath.Join(workspace, move.from))
	return err == nil && os.SameFile(src, dst)
}

// A symlink below the workspace can redirect a walk or move outside it.
func checkWorkspacePath(dir, name string) error {
	if !fs.ValidPath(name) || !filepath.IsLocal(name) || name == "." {
		return fmt.Errorf("invalid workspace path %q", name)
	}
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

func applyMoves(ctx context.Context, workspace string, moves []workspaceMove, logger *progressLogger) error {
	for _, move := range moves {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkWorkspacePath(workspace, move.from); err != nil {
			return err
		}
		// A destination can appear while Git jobs are running.
		if err := move.checkDestination(workspace, nil); err != nil {
			return err
		}
		src := filepath.Join(workspace, move.from)
		dst := filepath.Join(workspace, move.to)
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
