package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
)

func newGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	return cmd
}

func nonInteractiveGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// Environ derives PWD from Dir for Git and its hooks on Unix.
	cmd := newGitCommand(ctx, dir, args...)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
	return cmd
}

var plainGitArg = regexp.MustCompile(`^[a-zA-Z0-9_./:=@%+,-]+$`)

// Quote for display only. Git always receives the original argument slice.
func gitCommandLine(args []string) string {
	var line strings.Builder
	line.WriteString("git")
	for _, arg := range args {
		line.WriteByte(' ')
		if !plainGitArg.MatchString(arg) {
			line.WriteByte('\'')
			line.WriteString(strings.ReplaceAll(arg, "'", `'\''`))
			line.WriteByte('\'')
		} else {
			line.WriteString(arg)
		}
	}
	return line.String()
}

func (c *getCmdContext) gitOutput(args ...string) (string, error) {
	// Keep trace lines and warnings out of refs and configuration values.
	out, err := c.gitCommand(c.workingDir, args...).Output()
	if err != nil {
		err = fmt.Errorf("error executing '%s' in directory '%s': %w", gitCommandLine(args), c.workingDir, err)
	}
	return strings.TrimSpace(string(out)), err
}

// Forward release lookup diagnostics separately from the ref records.
// Avoid reporting the remote URL in errors from ls-remote.
func (c *getCmdContext) refOutput(args ...string) (string, error) {
	cmd := c.gitCommand(c.workingDir, args...)
	cmd.Stderr = c.stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func gitExitedWith(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

// Keep the end of Git's diagnostics when normal sync output is suppressed.
// A failed clone may have written many progress messages before the error.
type gitErrorOutput []byte

func (out *gitErrorOutput) Write(data []byte) (int, error) {
	const limit = 4096
	n := len(data)
	if n >= limit {
		*out = append((*out)[:0], data[n-limit:]...)
	} else {
		drop := max(0, len(*out)+n-limit)
		*out = append((*out)[drop:], data...)
	}
	return n, nil
}

func (c *getCmdContext) runGit(args ...string) error {
	if c.cmdEchoFunc != nil {
		c.cmdEchoFunc(args, c.workingDir)
	}
	cmd := c.gitCommand(c.workingDir, args...)
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	var diagnostics gitErrorOutput
	if c.stderr == io.Discard {
		cmd.Stderr = &diagnostics
	}
	if err := cmd.Run(); err != nil {
		if message := strings.TrimSpace(string(diagnostics)); message != "" {
			err = fmt.Errorf("%w: %s", err, message)
		}
		return fmt.Errorf("error executing '%s' in directory '%s': %w", gitCommandLine(args), c.workingDir, err)
	}
	return nil
}
