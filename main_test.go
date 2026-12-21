package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	// Run the test binary as a credential helper or a Git hook. A shell
	// script would correct a stale PWD before the hook could observe it.
	if mode := os.Getenv("ORGIT_TEST_AUTH_HELPER"); mode != "" {
		os.Exit(runAuthHelper(mode))
	}
	if output := os.Getenv("ORGIT_TEST_CHECKOUT_ENV"); output != "" {
		env := os.Getenv("PWD") + "\n" + os.Getenv("GIT_TERMINAL_PROMPT")
		if err := os.WriteFile(output, []byte(env), 0600); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestCommandFailures(t *testing.T) {
	defer func(level string) { logLevelFlag = level }(logLevelFlag)
	gitWorkspace(t)
	useWorkspaceProvider(t)
	project := testRemoteRepo("project")
	writeFile(t, filepath.Join(project.name.localPathAbsolute(), "notes"), "keep")
	next := testRemoteRepo("next")
	localRemote(t, next.cloneURL)

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"get URL", []string{"get", "https://git.example.org/bad%zz", next.cloneURL}, "invalid git url"},
		{"get checkout", []string{"get", project.cloneURL, next.cloneURL}, "not a git repository"},
		{"sync", []string{"sync", "invalid"}, "invalid repository name: invalid"},
		{"quiet sync", []string{"sync", "--log-level", "quiet", "invalid"}, "invalid repository name: invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRootCommand(tc.args)
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			err := root.Execute()
			if exitCode(err) != 1 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected failure containing %q, got %v", tc.want, err)
			}
			if stdout.Len() != 0 || stderr.String() != err.Error()+"\n" {
				t.Fatalf("expected a single diagnostic, stdout %q, stderr %q", stdout.String(), stderr.String())
			}
			checkAbsent(t, next.name.localPathAbsolute())
		})
	}
	checkFile(t, filepath.Join(project.name.localPathAbsolute(), "notes"), "keep")
}

func TestCommandUsageErrors(t *testing.T) {
	for _, name := range []string{"get", "sync"} {
		root := newRootCommand([]string{name})
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		if err := root.Execute(); exitCode(err) != 1 || !strings.Contains(stdout.String(), "Usage:") || !strings.Contains(stderr.String(), err.Error()) {
			t.Errorf("%s: err %v, stdout %q, stderr %q", name, err, stdout.String(), stderr.String())
		}
	}
}

func TestCancelledGetDoesNotClone(t *testing.T) {
	gitWorkspace(t)
	project := testRemoteRepo("project")
	localRemote(t, project.cloneURL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := newRootCommand([]string{"get", project.cloneURL})
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	err := root.ExecuteContext(ctx)
	if !errors.Is(err, context.Canceled) || exitCode(err) != 130 {
		t.Errorf("expected cancellation, got %v, stderr %q", err, stderr.String())
	}
	checkAbsent(t, project.name.localPathAbsolute())
}

func TestJSONCancelledSyncReturnsAfterCleanup(t *testing.T) {
	defer func(level string) { logLevelFlag = level }(logLevelFlag)
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	useWorkspaceProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := newRootCommand([]string{"sync", "--log-level", "debug", "--json", "git.example.org/team"})
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.ExecuteContext(ctx)
	if !errors.Is(err, context.Canceled) || exitCode(err) != 130 || stderr.Len() != 0 {
		t.Fatalf("expected silent cancellation, got %v, stderr %q", err, stderr.String())
	}
	if got := decodeOutput(t, stdout.Bytes()); got.Status != "cancelled" || len(got.Errors) != 1 || got.Errors[0].Code != "cancelled" {
		t.Fatalf("unexpected cancellation report: %+v", got)
	}
	if logLevelFlag != "debug" {
		t.Fatalf("sync did not restore the log level: %q", logLevelFlag)
	}
}
