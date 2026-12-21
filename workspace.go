package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	ignore "github.com/sabhiram/go-gitignore"
)

// Only a missing path is safe to treat as absent. Callers must stop on
// permission errors, symlink loops and other failures to inspect a checkout.
func statPath(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return info, err
}

func fileExists(path string) (bool, error) {
	info, err := statPath(path)
	return info != nil && !info.IsDir(), err
}

func dirExists(path string) (bool, error) {
	info, err := statPath(path)
	return info != nil && info.IsDir(), err
}

type ignorePatterns struct {
	files, dirs *ignore.GitIgnore
}

type syncWorkspace struct {
	root   string
	ignore ignorePatterns
}

func getIgnorePatterns(root string) (ignorePatterns, error) {
	name := filepath.Join(root, ".orgitignore")
	// Only an absent entry is optional. A dangling symlink or a file that
	// disappears between inspection and reading must stop sync.
	var data []byte
	_, err := os.Lstat(name)
	if err == nil {
		data, err = os.ReadFile(name)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return ignorePatterns{}, fmt.Errorf("cannot read ignore rules: %w", err)
	}
	lines := strings.Split(string(data), "\n")
	files := ignore.CompileIgnoreLines(lines...)
	// Match directories without adding a trailing slash to the path. A glob
	// like team/*/* would otherwise match the empty child in team/project/.
	// Normalize directory-only rules in place to preserve negation order.
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(strings.TrimRight(line, " \r"), "/")
	}
	return ignorePatterns{files: files, dirs: ignore.CompileIgnoreLines(lines...)}, nil
}

const workspaceHint = "Cannot determine the workspace. Set ORGIT_WORKSPACE"

func getWorkspaceDir() (string, error) {
	if dir := os.Getenv("ORGIT_WORKSPACE"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%s: %w", workspaceHint, err)
	}
	return filepath.Join(home, "orgit"), nil
}

func checkoutDir(root string, gitURL *url.URL) string {
	return strings.TrimSuffix(filepath.Join(root, gitURL.Host, gitURL.Path), ".git")
}
