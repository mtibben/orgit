//go:build !unix

package cmd

import (
	"context"
	"os/exec"
	"time"
)

func syncShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sh", "-c", "exec "+command)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
