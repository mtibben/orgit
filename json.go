package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// Keep the output schema independent of terminal formatting and provider types.
type jsonReport struct {
	Status       string           `json:"status,omitempty"`
	Summary      *jsonSummary     `json:"summary,omitempty"`
	Repositories []jsonRepository `json:"repositories"`
	Moves        []jsonMove       `json:"moves,omitempty"`
	Errors       []jsonError      `json:"errors"`
}

type jsonRepository struct {
	Path   string `json:"path"`
	Action string `json:"action,omitempty"`
	*jsonRepoStatus
	*jsonCheckout
}

type jsonRepoStatus struct {
	Branch     string `json:"branch"`
	Dirty      bool   `json:"dirty"`
	Ahead      int    `json:"ahead"`
	Behind     int    `json:"behind"`
	Staged     int    `json:"staged"`
	Modified   int    `json:"modified"`
	Untracked  int    `json:"untracked"`
	Conflicted int    `json:"conflicted"`
}

type jsonCheckout struct {
	RequestedRef string `json:"requested_ref,omitempty"`
	ResolvedRef  string `json:"resolved_ref,omitempty"`
	Commit       string `json:"commit,omitempty"`
}

type jsonSummary struct {
	Total      int `json:"total"`
	Cloned     int `json:"cloned"`
	Updated    int `json:"updated"`
	Skipped    int `json:"skipped"`
	Archived   int `json:"archived"`
	Failed     int `json:"failed"`
	Unfinished int `json:"unfinished"`
}

type jsonMove struct {
	Action string `json:"action"`
	From   string `json:"from"`
	To     string `json:"to"`
}

type jsonError struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

func newJSONReport() *jsonReport {
	return &jsonReport{Repositories: []jsonRepository{}, Errors: []jsonError{}}
}

// Git diagnostics, command lines and API responses can contain credentials.
// Use fixed messages and workspace paths, never the raw error or input URL.
func (r *jsonReport) fail(code, path, message string) {
	r.Errors = append(r.Errors, jsonError{code, path, message})
}

func (r *jsonReport) write(out io.Writer) error {
	if err := json.NewEncoder(out).Encode(r); err != nil {
		return err
	}
	if len(r.Errors) != 0 {
		return errors.New("command failed")
	}
	return nil
}

func workspaceRelative(root, dir string) string {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// Workers only append outcomes under the progress lock. Convert paths, sort
// and build errors after all workers have returned.
func (r *jsonReport) finishSync(root string, stats syncStats, err error) {
	r.Summary = &jsonSummary{
		Total: stats.total, Cloned: stats.cloned, Updated: stats.updated,
		Skipped: stats.skipped, Archived: stats.archived, Failed: stats.failed,
		Unfinished: stats.unfinished(),
	}
	for i := range r.Repositories {
		repo := &r.Repositories[i]
		repo.Path = workspaceRelative(root, repo.Path)
	}
	slices.SortFunc(r.Repositories, func(a, b jsonRepository) int {
		if cmp := strings.Compare(a.Path, b.Path); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Action, b.Action)
	})
	for _, repo := range r.Repositories {
		if repo.Action == "failed" {
			r.fail("repository_failed", repo.Path, "Could not sync repository")
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		r.Status = "cancelled"
		r.fail("cancelled", "", "Sync cancelled")
	case err != nil:
		r.Status = "incomplete"
		if len(r.Errors) == 0 {
			r.fail("sync_failed", "", "Could not start sync. Check the organization URL and provider configuration")
		}
	default:
		r.Status = "complete"
	}
}

func addJSONFlag(cmd *cobra.Command, enabled *bool) {
	cmd.Flags().BoolVar(enabled, "json", false, "Write results and errors as one JSON document")
	validate := cmd.Args
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		if !*enabled {
			return validate(cmd, args)
		}
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := validate(cmd, args); err != nil {
			return invalidJSONArguments(cmd, "Usage: "+cmd.UseLine())
		}
		return nil
	}
}

// pflag stops on the first bad flag, which can precede --json. Only on
// parse errors, check the original arguments for the last JSON setting.
func jsonRequested(cmd *cobra.Command, args []string) bool {
	if cmd.Flags().Lookup("json") == nil {
		return false
	}
	enabled := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if !strings.HasPrefix(args[i], "--") {
			continue
		}
		name, value, explicit := strings.Cut(args[i][2:], "=")
		if name == "json" {
			if !explicit {
				enabled = true
			} else if b, err := strconv.ParseBool(value); err == nil {
				enabled = b
			}
		} else if flag := cmd.Flags().Lookup(name); !explicit && flag != nil && flag.NoOptDefVal == "" {
			i++ // The next argument is a flag value.
		}
	}
	return enabled
}

func invalidJSONArguments(cmd *cobra.Command, message string) error {
	report := newJSONReport()
	report.fail("invalid_arguments", "", message)
	return report.write(cmd.OutOrStdout())
}

func workspaceFailure(cmd *cobra.Command, jsonOutput bool, err error) error {
	cmd.SilenceUsage = true
	if !jsonOutput {
		return err
	}
	report := newJSONReport()
	report.fail("workspace_unavailable", "", workspaceHint)
	return report.write(cmd.OutOrStdout())
}
