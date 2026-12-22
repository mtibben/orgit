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

func TestSyncLogLevelIsolation(t *testing.T) {
	first := newRootCommand(nil)
	syncCmd, _, err := first.Find([]string{"sync"})
	if err != nil {
		t.Fatal(err)
	}
	if err := syncCmd.Flags().Set("log-level", "debug"); err != nil {
		t.Fatal(err)
	}
	second := newRootCommand([]string{"sync", "--log-level", "quiet", "invalid"})
	var stderr bytes.Buffer
	second.SetErr(&stderr)
	if err := second.Execute(); err == nil {
		t.Fatal("expected an invalid namespace")
	}
	if got := syncCmd.Flag("log-level").Value.String(); got != "debug" {
		t.Fatalf("another command changed the log level to %q", got)
	}
}

func TestGetUsesCommandGitlabHosts(t *testing.T) {
	gitWorkspace(t)
	project := testRemoteRepo("project")
	localRemote(t, project.cloneURL)
	t.Setenv("GITLAB_HOSTS", "git.example.org")
	root := newRootCommand([]string{"get", "--json", project.name.String()})
	t.Setenv("GITLAB_HOSTS", "other.example.org")
	var stdout bytes.Buffer
	root.SetOut(&stdout)
	if err := root.Execute(); err != nil {
		t.Fatalf("get failed with configured host: %v, %s", err, stdout.String())
	}
	checkFile(t, filepath.Join(project.name.localPathAbsolute(), "tracked"), "original")
}

func TestSyncUsesCommandGitlabHosts(t *testing.T) {
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	args := []string{"sync", "--log-level", "quiet", "git.example.org/team"}
	t.Setenv("GITLAB_HOSTS", "git.example.org")
	first := newRootCommand(args)
	t.Setenv("GITLAB_HOSTS", "other.example.org")
	second := newRootCommand(args)

	// Cancellation stops a recognized host at credential lookup, before any API request.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr bytes.Buffer
	first.SetErr(&stderr)
	second.SetErr(&stderr)
	if err := first.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first command lost its configured host: %v", err)
	}
	if err := second.ExecuteContext(ctx); err == nil || !strings.Contains(err.Error(), "GITLAB_HOSTS") {
		t.Fatalf("second command inherited the first command's host: %v", err)
	}
}

func TestCommandFailures(t *testing.T) {
	gitWorkspace(t)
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
	t.Setenv("ORGIT_WORKSPACE", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	args := []string{"sync", "--log-level", "debug", "--json", "git.example.org/team"}
	root := newRootCommandWithProviders(args, repoProviders{newWorkspaceProvider()})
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
	syncCmd, _, err := root.Find(args)
	if err != nil {
		t.Fatal(err)
	}
	if got := syncCmd.Flag("log-level").Value.String(); got != "debug" {
		t.Fatalf("JSON mode changed the log level to %q", got)
	}
}
