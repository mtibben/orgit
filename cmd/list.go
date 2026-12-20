package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/mtibben/orgit/syncprinter"
	"github.com/spf13/cobra"
)

var ignoreDirs []string = []string{
	archiveDir, // compatibility with git-workspace
	trashDir,
}

func cleanString(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsGraphic(r) {
			return r
		}
		return ' '
	}, s)
}

func doExecQuietWithOutput(dir string, shCmd string) (string, error) {
	cmd := newShellCmd(shCmd)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	singleLineOut := cleanString(string(out))
	if err != nil {
		return singleLineOut, fmt.Errorf("%s: %s: exit status %d: %s", dir, shCmd, cmd.ProcessState.ExitCode(), singleLineOut)
	}
	return singleLineOut, nil
}

func printDirs(output *syncprinter.Printer, baseDir, dir string, printFullPath, flagDirty bool) {
	fullDir := filepath.Join(baseDir, dir)
	if printFullPath {
		dir = fullDir
	}
	if flagDirty {
		out, err := doExecQuietWithOutput(fullDir, "git status --porcelain")
		if err != nil {
			syncprinter.Println(err.Error())
			return
		}

		if len(out) > 0 {
			output.Println(dir)
		}
	} else {
		output.Println(dir)
	}
}

func init() {
	rootCmd.AddCommand(newListCommand())
}

func newListCommand() *cobra.Command {
	var flagDirty bool
	var printFullPath bool
	var archived bool

	var cmdList = &cobra.Command{
		Use:   "list",
		Short: "List git repositories",
		Long:  "List git repositories in DIR, or in the workspace path if DIR is not specified.",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			output := syncprinter.NewPrinter(cmd.OutOrStdout())
			baseDir := getWorkspaceDir()
			if archived {
				baseDir = filepath.Join(baseDir, archiveDir)
			}

			wg := sync.WaitGroup{}
			forEachGitDirIn(baseDir, func(relativeDir string) {
				wg.Add(1)
				go func() {
					defer wg.Done()

					printDirs(output, baseDir, relativeDir, printFullPath, flagDirty)
				}()
			})
			wg.Wait()
		},
	}

	cmdList.Flags().BoolVar(&flagDirty, "dirty", false, "Filter by git directories with uncommitted changes")
	cmdList.Flags().BoolVar(&printFullPath, "full-path", false, "Print the absolute path of each git directory")
	cmdList.Flags().BoolVar(&archived, "archived", false, "List archived git directories")
	return cmdList
}

func forEachGitDirIn(baseDir string, doFunc func(path string)) {
	fsys := os.DirFS(baseDir)
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			panic(err)
		}

		if d.IsDir() {
			if slices.Contains(ignoreDirs, d.Name()) {
				return fs.SkipDir
			}

			if i, err := fs.Stat(fsys, filepath.Join(path, ".git")); err == nil {
				if i.IsDir() {
					doFunc(path)
				}
				return fs.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		panic(err)
	}
}
