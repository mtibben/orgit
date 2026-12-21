package main

import (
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

func getIgnorePatterns() ignorePatterns {
	data, err := os.ReadFile(filepath.Join(getWorkspaceDir(), ".orgitignore"))
	if err != nil {
		data = nil
	}
	lines := strings.Split(string(data), "\n")
	files := ignore.CompileIgnoreLines(lines...)
	// Match directories without adding a trailing slash to the path. A glob
	// like team/*/* would otherwise match the empty child in team/project/.
	// Normalize directory-only rules in place to preserve negation order.
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(strings.TrimRight(line, " \r"), "/")
	}
	return ignorePatterns{files: files, dirs: ignore.CompileIgnoreLines(lines...)}
}

func getWorkspaceDir() string {
	if dir := os.Getenv("ORGIT_WORKSPACE"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	return filepath.Join(home, "orgit")
}

func getLocalDir(gitUrl *url.URL) string {
	localDir := filepath.Join(getWorkspaceDir(), gitUrl.Host, gitUrl.Path)
	localDir = strings.TrimSuffix(localDir, ".git")

	return localDir
}
