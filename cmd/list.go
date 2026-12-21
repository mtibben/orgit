package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/sourcegraph/conc/iter"
	"github.com/spf13/cobra"
)

const listWorkerLimit = 16

var ignoreDirs = []string{archiveDir, trashDir}

func init() {
	rootCmd.AddCommand(newListCommand())
}

type listOptions struct {
	dirty, fullPath, archived, status bool
}

func newListCommand() *cobra.Command {
	var opts listOptions
	cmd := &cobra.Command{
		Use:          "list",
		Short:        "List Git repositories in the workspace",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			baseDir := getWorkspaceDir()
			if opts.archived {
				baseDir = filepath.Join(baseDir, archiveDir)
			}
			return opts.list(cmd.Context(), baseDir, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&opts.dirty, "dirty", false, "Show only repositories with uncommitted changes")
	cmd.Flags().BoolVar(&opts.fullPath, "full-path", false, "Print the absolute path of each repository")
	cmd.Flags().BoolVar(&opts.archived, "archived", false, "List archived repositories")
	cmd.Flags().BoolVar(&opts.status, "status", false, "Show branch, file changes and commits ahead of or behind the upstream without fetching")
	return cmd
}

type listEntry struct {
	dir    string
	status repoStatus
	err    error
}

func (opts listOptions) list(ctx context.Context, baseDir string, out io.Writer) error {
	if opts.fullPath {
		absolute, err := filepath.Abs(baseDir)
		if err != nil {
			return err
		}
		baseDir = absolute
	}
	entries, err := workspaceRepos(baseDir)
	if err != nil {
		return err
	}
	if opts.status || opts.dirty {
		// Fill rows in place so slow repositories never change the output order.
		workers := iter.Iterator[listEntry]{MaxGoroutines: listWorkerLimit}
		workers.ForEach(entries, func(entry *listEntry) {
			if ctx.Err() == nil {
				entry.status, entry.err = readRepoStatus(ctx, filepath.Join(baseDir, entry.dir), opts.status)
			}
		})
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	var table *tabwriter.Writer
	if opts.status {
		table = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "REPOSITORY\tBRANCH\tSTATUS")
	}
	var errs []error
	for _, entry := range entries {
		dir := entry.dir
		if opts.fullPath {
			dir = filepath.Join(baseDir, dir)
		}
		if entry.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", dir, entry.err))
			continue
		}
		if opts.dirty && !entry.status.dirty() {
			continue
		}
		if table == nil {
			if _, err := fmt.Fprintln(out, dir); err != nil {
				return err
			}
			continue
		}
		// A tab or newline in a directory name must not create another row.
		if strings.IndexFunc(dir, unicode.IsControl) >= 0 {
			dir = strconv.Quote(dir)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\n", dir, entry.status.branch, entry.status.summary())
	}
	if table != nil {
		errs = append(errs, table.Flush())
	}
	return errors.Join(errs...)
}

func workspaceRepos(baseDir string) ([]listEntry, error) {
	var entries []listEntry
	fsys := os.DirFS(baseDir)
	err := fs.WalkDir(fsys, ".", func(dir string, d fs.DirEntry, err error) error {
		if err != nil {
			if dir == "." && errors.Is(err, fs.ErrNotExist) {
				return nil // No workspace or archive yet.
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if slices.Contains(ignoreDirs, d.Name()) {
			return fs.SkipDir
		}
		info, err := fs.Stat(fsys, path.Join(dir, ".git"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			entries = append(entries, listEntry{dir: dir})
		}
		return fs.SkipDir
	})
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", baseDir, err)
	}
	slices.SortFunc(entries, func(a, b listEntry) int { return strings.Compare(a.dir, b.dir) })
	return entries, nil
}
