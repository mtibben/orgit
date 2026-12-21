package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"
)

type releaseTag struct {
	name, object string
}

// ls-remote --refs and for-each-ref both report the tag object itself,
// including for annotated tags. Compare full records to detect retagging.
func latestRelease(refs string, detachedTags map[string]bool) (releaseTag, error) {
	var best releaseTag
	var version string
	safe := detachedTags == nil
	for refs != "" {
		var line string
		line, refs, _ = strings.Cut(refs, "\n")
		object, ref, ok := strings.Cut(line, "\t")
		name, tag := strings.CutPrefix(ref, "refs/tags/")
		if !ok || !tag || object == "" {
			continue
		}
		v := "v" + strings.TrimPrefix(name, "v")
		// x/mod also accepts shorthand v1 and v1.2. Require all three
		// components and ignore build metadata when comparing versions.
		core, _, _ := strings.Cut(v, "+")
		if strings.Count(core, ".") != 2 || !semver.IsValid(v) || semver.Prerelease(v) != "" {
			continue
		}
		if detachedTags[line] {
			safe = true
		}
		// Equal-precedence tags use lexical order, independent of how
		// the remote lists them.
		if cmp := semver.Compare(v, version); cmp > 0 || (cmp == 0 && name < best.name) {
			best = releaseTag{name, object}
			version = v
		}
	}
	if best.name == "" {
		return releaseTag{}, errors.New("no stable semantic version tags found on the remote")
	}
	if !safe {
		return releaseTag{}, errors.New("HEAD is detached and does not match a stable tag on the remote")
	}
	return best, nil
}

// Keep Git and SSH diagnostics out of the machine-readable ref records.
func (c *getCmdContext) refOutput(command string) (string, error) {
	cmd := c.shellCommand(command)
	cmd.Dir = c.workingDir
	cmd.Stderr = c.stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// Only leave a detached checkout when its commit remains reachable via
// a local release tag that the remote also advertises.
func (c *getCmdContext) detachedTags() (map[string]bool, error) {
	detached, err := c.isDetachedHead()
	if err != nil {
		return nil, fmt.Errorf("checking HEAD before release lookup: %w", err)
	}
	if !detached {
		return nil, nil
	}
	out, err := c.refOutput("git for-each-ref --points-at=HEAD --format='%(objectname)%09%(refname)' refs/tags")
	if err != nil {
		return nil, fmt.Errorf("checking tags at HEAD: %w", err)
	}
	tags := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		tags[line] = true
	}
	return tags, nil
}

func (c *getCmdContext) getLatest(repo *url.URL, existing bool) error {
	var atHead map[string]bool
	lookup := *c
	if existing {
		if err := c.checkUpdateLock(); err != nil {
			return err
		}
		var err error
		atHead, err = c.detachedTags()
		if err != nil {
			return err
		}
	} else {
		lookup.workingDir = "" // the clone does not exist yet
	}
	refs, err := lookup.refOutput("git ls-remote --tags --refs -- " + shellArg(repo.String()))
	if err != nil {
		return fmt.Errorf("listing remote tags: %w", err)
	}
	tag, err := latestRelease(refs, atHead)
	if err != nil {
		return fmt.Errorf("resolving @latest for %s: %w", c.workingDir, err)
	}
	if c.result != nil {
		c.result.ResolvedRef = tag.name
	}
	if c.stdout != nil {
		if _, err := fmt.Fprintf(c.stdout, "Resolved @latest to %s\n", tag.name); err != nil {
			return err
		}
	}
	if !existing {
		return c.cloneRelease(repo, tag)
	}
	if err := c.fixRemoteConfig(repo); err != nil {
		return err
	}
	ref := "refs/tags/" + tag.name
	if !atHead[tag.object+"\t"+ref] {
		// Never force a local tag to move or fetch dependencies from old URLs.
		if err := c.echoEvalf("git fetch --no-tags --no-recurse-submodules origin %s", shellArg(ref+":"+ref)); err != nil {
			return err
		}
		if err := c.checkoutRelease(tag, true); err != nil {
			return err
		}
	}
	// An interrupted update may have checked out only the parent.
	return c.updateReleaseSubmodules()
}

// A plain get skips existing clones. Publish the checkout only once the
// advertised release and all its submodules are ready.
func (c *getCmdContext) cloneRelease(repo *url.URL, tag releaseTag) (err error) {
	parent := filepath.Dir(c.workingDir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".orgit-")
	if err != nil {
		return err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(tmp); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()

	clone := *c
	clone.workingDir = filepath.Join(tmp, filepath.Base(c.workingDir))
	if err := clone.cloneRepo(repo.String(), "--no-checkout --no-recurse-submodules"); err != nil {
		return err
	}
	if err := clone.checkoutRelease(tag, false); err != nil {
		return err
	}
	// A fresh clone has no cached submodule URLs.
	if err := clone.echoEval("git submodule update --init --recursive"); err != nil {
		return err
	}
	return os.Rename(clone.workingDir, c.workingDir)
}

func (c *getCmdContext) checkoutRelease(tag releaseTag, stashChanges bool) error {
	// Check the advertised object and peel it to a commit before stashing.
	// A branch with the same name must never win over the selected tag.
	ref := "refs/tags/" + tag.name
	resolved, err := c.refOutput("git rev-parse " + shellArg(ref) + " " + shellArg(ref+"^{commit}"))
	if err != nil {
		return fmt.Errorf("resolving tag %q to a commit: %w", tag.name, err)
	}
	object, commit, ok := strings.Cut(resolved, "\n")
	if !ok || object != tag.object {
		return fmt.Errorf("tag %q changed during @latest resolution", tag.name)
	}
	if c.result != nil {
		c.result.Commit = commit
	}
	if stashChanges {
		if err := c.stash(); err != nil {
			return err
		}
	}
	return c.echoEvalf("git checkout --detach --no-recurse-submodules %s --", shellArg(commit))
}

func (c *getCmdContext) updateReleaseSubmodules() error {
	hasModules, err := fileExists(filepath.Join(c.workingDir, ".gitmodules"))
	if err != nil || !hasModules {
		return err
	}
	// Recursive sync alone reads stale .gitmodules in nested checkouts.
	// foreach runs the command in each parent before descending into it.
	const updateLevel = "git submodule sync && git -c fetch.recurseSubmodules=false submodule update --init"
	if err := c.echoEval(updateLevel); err != nil {
		return err
	}
	const updateNested = "if test -f .gitmodules; then " + updateLevel + "; fi"
	return c.echoEvalf("git submodule foreach --quiet --recursive %s", shellArg(updateNested))
}
