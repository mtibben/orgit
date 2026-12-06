//go:build unix

package cmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestCancelSyncCommandStopsHelpers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := syncShellCommand(ctx, `sh -c 'trap "exit 1" TERM; sh -c "echo \$\$; exec sleep 60"; exit 0'`)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var helperPID int
	if _, err := fmt.Fscan(bufio.NewReader(out), &helperPID); err != nil {
		t.Fatal(err)
	}
	helper, err := os.FindProcess(helperPID)
	if err != nil {
		t.Fatal(err)
	}
	defer helper.Release()
	cancel()
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected the interrupted command to fail")
	}
	deadline := time.Now().Add(3 * time.Second)
	for helper.Signal(syscall.Signal(0)) == nil {
		if time.Now().After(deadline) {
			_ = helper.Kill()
			t.Fatal("helper still running after cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
