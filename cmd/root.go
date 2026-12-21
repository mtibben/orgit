package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	ignore "github.com/sabhiram/go-gitignore"
	"github.com/spf13/cobra"
)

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

var rootCmd = &cobra.Command{
	Use:   "orgit",
	Short: "orgit is a tool for organising git repositories",
}

func Execute(version string) {
	rootCmd.Version = version
	if err := rootCmd.Execute(); err != nil {
		// Cobra already writes command errors to stderr. Keep stdout usable in pipelines.
		os.Exit(1)
	}
}
