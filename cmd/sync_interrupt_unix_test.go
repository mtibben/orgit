//go:build unix

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type stalledProvider struct {
	*workspaceProvider
}

func (stalledProvider) ListRepos(ctx context.Context, _ string, _ bool, _ chan RemoteRepo) error {
	// The signal handler is installed and sync is waiting for the first page.
	fmt.Println("ready")
	<-ctx.Done()
	return ctx.Err()
}

func TestSyncInterruptDuringDiscovery(t *testing.T) {
	// Run the CLI in a child because it handles process signals and calls os.Exit.
	if os.Getenv("ORGIT_TEST_INTERRUPT") == "1" {
		provider := useWorkspaceProvider(t)
		KnownGitProviders = []RepoProvider{stalledProvider{provider}}
		rootCmd.SetArgs([]string{"sync", "git.example.org/team"})
		Execute("test")
		t.Fatal("interrupted sync returned success")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSyncInterruptDuringDiscovery$")
	child.Env = append(os.Environ(), "ORGIT_TEST_INTERRUPT=1", "ORGIT_WORKSPACE="+t.TempDir())
	var stderr bytes.Buffer
	child.Stderr = &stderr
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		cancel()
		_ = child.Wait()
		t.Fatalf("sync failed to start listing: %q, %v, %s", line, err, stderr.String())
	}
	if err := child.Process.Signal(os.Interrupt); err != nil {
		cancel()
		_ = child.Wait()
		t.Fatal(err)
	}
	if err := child.Wait(); child.ProcessState.ExitCode() != 130 {
		t.Fatalf("expected exit 130 on first interrupt, got %v: %s", err, stderr.String())
	}
	for _, want := range []string{"Listing repositories", "Aborting sync", "Sync cancelled"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("missing %q in %q", want, stderr.String())
		}
	}
}
