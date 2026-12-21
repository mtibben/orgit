//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const syncCommandGracePeriod = 2 * time.Second

func syncShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sh", "-c", "exec "+command)
	// Parallel jobs cannot share terminal prompts. A new session also keeps
	// SSH from being suspended by SIGTTIN when it tries to read /dev/tty.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Cancel = func() error {
		return stopSyncProcessGroup(cmd.Process.Pid)
	}
	cmd.WaitDelay = syncCommandGracePeriod
	return cmd
}

func stopSyncProcessGroup(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err != nil {
		return err
	}

	// Git can exit before its helpers. Wait for the group so cancellation
	// still reaches helpers that have already closed their output pipes.
	deadline := time.Now().Add(syncCommandGracePeriod)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
