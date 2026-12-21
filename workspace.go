package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	ignore "github.com/sabhiram/go-gitignore"
)

var osUserHomeDirFunc = os.UserHomeDir

func fileExists(path string) bool {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false
	}
	return !info.IsDir()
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
	return sync.OnceValue(func() string {
		baseDirFromEnv := os.Getenv("ORGIT_WORKSPACE")
		if baseDirFromEnv != "" {
			return baseDirFromEnv
		}

		homedir, err := osUserHomeDirFunc()
		if err != nil {
			panic(err)
		}
		return filepath.Join(homedir, "orgit")
	})()
}

func getLocalDir(gitUrl *url.URL) string {
	localDir := filepath.Join(getWorkspaceDir(), gitUrl.Host, gitUrl.Path)
	localDir = strings.TrimSuffix(localDir, ".git")

	return localDir
}

func dirExists(dir string) bool {
	info, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return false
	}
	return info.IsDir()
}

func isGitRepo(dir string) bool {
	return dirExists(filepath.Join(dir, ".git"))
}
