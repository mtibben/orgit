//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type stalledProvider struct {
	*workspaceProvider
}

func (stalledProvider) listRepos(ctx context.Context, _ string, _ bool, _ chan remoteRepo) error {
	// The signal handler is installed and sync is waiting for the first page.
	fmt.Println("ready")
	<-ctx.Done()
	return ctx.Err()
}

func TestSyncInterruptDuringDiscovery(t *testing.T) {
	// Run the CLI in a child because it handles process signals and calls os.Exit.
	if mode := os.Getenv("ORGIT_TEST_INTERRUPT"); mode != "" {
		provider := useWorkspaceProvider(t)
		knownGitProviders = []repoProvider{stalledProvider{provider}}
		os.Args = []string{"orgit", "sync", "git.example.org/team"}
		switch mode {
		case "json":
			os.Args = append(os.Args, "--json")
		case "quiet":
			os.Args = append(os.Args, "--log-level", "quiet")
		}
		main()
		t.Fatal("interrupted sync returned success")
	}

	for _, mode := range []string{"text", "quiet", "json"} {
		t.Run(mode, func(t *testing.T) { interruptSync(t, mode) })
	}
}

func interruptSync(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSyncInterruptDuringDiscovery$")
	child.Env = append(os.Environ(), "ORGIT_TEST_INTERRUPT="+mode, "ORGIT_WORKSPACE="+t.TempDir())
	var stderr bytes.Buffer
	child.Stderr = &stderr
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || line != "ready\n" {
		cancel()
		_ = child.Wait() //nolint:errcheck // Reap the cancelled child and report the original failure.
		t.Fatalf("sync failed to start listing: %q, %v, %s", line, err, stderr.String())
	}
	if err := child.Process.Signal(os.Interrupt); err != nil {
		cancel()
		_ = child.Wait() //nolint:errcheck // Reap the cancelled child and report the signal failure.
		t.Fatal(err)
	}
	output, readErr := io.ReadAll(reader)
	if err := child.Wait(); child.ProcessState.ExitCode() != 130 || readErr != nil {
		t.Fatalf("expected exit 130 on first interrupt, got %v: %s", err, stderr.String())
	}
	if mode == "json" {
		got := decodeOutput(t, output)
		if got.Status != "cancelled" || got.Summary["total"] != 0 || len(got.Errors) != 1 || got.Errors[0].Code != "cancelled" || stderr.Len() > 0 {
			t.Fatalf("unexpected interrupted output: %s, stderr %q", output, stderr.String())
		}
		return
	}
	if len(output) != 0 || strings.Contains(stderr.String(), "context canceled") || strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("unexpected interrupt output: %q, stderr %q", output, stderr.String())
	}
	if mode == "quiet" {
		if got := stderr.String(); got != "Sync cancelled.\n" {
			t.Fatalf("quiet cancellation: %q", got)
		}
		return
	}
	for _, want := range []string{"Listing repositories", "Aborting sync", "Sync cancelled"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("missing %q in %q", want, stderr.String())
		}
	}
}
