package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

type repoStatus struct {
	branch                                  string
	ahead, behind                           int
	staged, modified, untracked, conflicted int
}

func (s repoStatus) dirty() bool {
	return s.staged+s.modified+s.untracked+s.conflicted > 0
}

func (s repoStatus) summary() string {
	var parts []string
	var commits []string
	if s.ahead > 0 {
		commits = append(commits, fmt.Sprintf("↑%d", s.ahead))
	}
	if s.behind > 0 {
		commits = append(commits, fmt.Sprintf("↓%d", s.behind))
	}
	if len(commits) > 0 {
		parts = append(parts, strings.Join(commits, " "))
	}
	for _, change := range []struct {
		count int
		label string
	}{
		{s.staged, "staged"},
		{s.modified, "modified"},
		{s.untracked, "untracked"},
		{s.conflicted, "conflicted"},
	} {
		if change.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", change.count, change.label))
		}
	}
	if len(parts) == 0 {
		return "clean"
	}
	return strings.Join(parts, ", ")
}

func readRepoStatus(ctx context.Context, dir string, details bool) (repoStatus, error) {
	args := []string{"--no-optional-locks", "status", "--porcelain=v2", "-z"}
	if details {
		args = append(args, "--branch", "--ahead-behind", "--untracked-files=all")
	} else {
		// Override status.showUntrackedFiles for both formats. The dirty
		// filter only needs to know that an untracked directory exists.
		args = append(args, "--untracked-files=normal")
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// A partial clone may otherwise try to retrieve missing objects on demand.
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return repoStatus{}, fmt.Errorf("git status: %s", strings.TrimSpace(string(exit.Stderr)))
		}
		return repoStatus{}, fmt.Errorf("git status: %w", err)
	}
	return parseRepoStatus(string(out))
}

// Porcelain v2 with -z separates records with NUL, even for names containing
// newlines. A rename or copy has an extra NUL-delimited original path.
func parseRepoStatus(data string) (repoStatus, error) {
	var status repoStatus
	var oid string
	for data != "" {
		record, rest, ok := strings.Cut(data, "\x00")
		if !ok || len(record) < 2 || record[1] != ' ' {
			return repoStatus{}, fmt.Errorf("invalid git status record")
		}
		data = rest
		switch record[0] {
		case '#':
			key, value, _ := strings.Cut(record[2:], " ")
			switch key {
			case "branch.oid":
				oid = value
			case "branch.head":
				// Avoid retaining the entire status output for every repository.
				status.branch = strings.Clone(value)
			case "branch.ab":
				if _, err := fmt.Sscanf(value, "+%d -%d", &status.ahead, &status.behind); err != nil {
					return repoStatus{}, fmt.Errorf("invalid upstream counts %q: %w", value, err)
				}
			}
		case '1', '2':
			if len(record) < 5 {
				return repoStatus{}, fmt.Errorf("missing git status codes")
			}
			// X is the index, Y is the worktree. A file can have changes in both.
			if record[2] != '.' {
				status.staged++
			}
			if record[3] != '.' {
				status.modified++
			}
			if record[0] == '2' {
				_, data, ok = strings.Cut(data, "\x00")
				if !ok {
					return repoStatus{}, fmt.Errorf("missing original path for rename or copy")
				}
			}
		case 'u':
			status.conflicted++
		case '?':
			status.untracked++
		}
	}
	if status.branch == "(detached)" {
		status.branch = "detached@" + oid[:min(len(oid), 12)]
	}
	return status, nil
}
