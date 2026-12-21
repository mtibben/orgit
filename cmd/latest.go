package cmd

import (
	"errors"
	"fmt"
	"net/url"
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
	cmd.Dir = c.WorkingDir
	cmd.Stderr = c.Stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// Only leave a detached checkout when its commit remains reachable via
// a local release tag that the remote also advertises.
func (c *getCmdContext) detachedTags() (map[string]bool, error) {
	if _, err := c.doExec("git symbolic-ref --quiet HEAD"); err == nil {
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
		lookup.WorkingDir = "" // the clone does not exist yet
	}
	refs, err := lookup.refOutput("git ls-remote --tags --refs -- " + shellArg(repo.String()))
	if err != nil {
		return fmt.Errorf("listing remote tags: %w", err)
	}
	tag, err := latestRelease(refs, atHead)
	if err != nil {
		return fmt.Errorf("resolving @latest for %s: %w", c.WorkingDir, err)
	}
	ref := "refs/tags/" + tag.name
	if c.Stdout != nil {
		fmt.Fprintf(c.Stdout, "Resolved @latest to %s\n", tag.name)
	}
	if existing {
		if err := c.fixRemoteConfig(repo); err != nil {
			return err
		}
		if atHead[tag.object+"\t"+ref] {
			return nil // Already on this release. Leave local edits alone.
		}
		// Never force a local tag to move or fetch unrelated tags.
		// The release may change a submodule URL. Fetch its dependencies
		// only after the new .gitmodules is in place.
		if err := c.echoEvalf("git fetch --no-tags --no-recurse-submodules origin %s", shellArg(ref+":"+ref)); err != nil {
			return err
		}
	} else if err := c.cloneRepo(repo.String(), "--no-checkout --no-recurse-submodules"); err != nil {
		return err
	}

	// Check the advertised object and peel it to a commit before stashing.
	// A branch with the same name must never win over the selected tag.
	resolved, err := c.refOutput("git rev-parse " + shellArg(ref) + " " + shellArg(ref+"^{commit}"))
	if err != nil {
		return fmt.Errorf("resolving tag %q to a commit: %w", tag.name, err)
	}
	object, commit, ok := strings.Cut(resolved, "\n")
	if !ok || object != tag.object {
		return fmt.Errorf("tag %q changed during @latest resolution", tag.name)
	}
	if existing {
		if err := c.stash(); err != nil {
			return err
		}
	}
	if err := c.echoEvalf("git checkout --detach --no-recurse-submodules %s --", shellArg(commit)); err != nil {
		return err
	}
	if existing && fileExists(filepath.Join(c.WorkingDir, ".gitmodules")) {
		return c.echoEval("git submodule sync --recursive")
	}
	return nil
}
