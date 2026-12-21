//go:build !unix

package main

import (
	"context"
	"os/exec"
	"time"
)

func syncGitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := nonInteractiveGitCommand(ctx, args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
