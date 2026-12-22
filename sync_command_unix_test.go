//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCheckoutHookEnvironment(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"get", "sync"} {
		t.Run(command, func(t *testing.T) {
			gitWorkspace(t)
			project := testRemoteRepo("project")
			localRemote(t, project.cloneURL)
			if err := getProject(t, mustParseGitRepo(project.cloneURL), false); err != nil {
				t.Fatal(err)
			}
			dir := project.name.localPathAbsolute()
			hooks := t.TempDir()
			if err := os.Symlink(exe, filepath.Join(hooks, "post-checkout")); err != nil {
				t.Fatal(err)
			}
			git(t, dir, "config", "core.hooksPath", hooks)
			output := filepath.Join(hooks, "environment")
			t.Setenv("ORGIT_TEST_CHECKOUT_ENV", output)
			t.Setenv("GIT_TERMINAL_PROMPT", "1")
			if command == "get" {
				runJSON(t, false, "get", "--json", "--update", project.cloneURL)
			} else {
				runJSONWithProviders(t, repoProviders{newWorkspaceProvider(project)}, false, "sync", "--json", "git.example.org/team")
			}
			checkFile(t, output, dir+"\n0")
		})
	}
}

func TestCancelSyncCommandStopsHelpers(t *testing.T) {
	for _, test := range []struct{ name, trap string }{
		{"graceful", ""},
		{"ignores TERM", "trap '' TERM"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := syncGitCommand(ctx, "", "-c", `alias.hold=!sh -c "$ORGIT_TEST_HELPER" & wait`, "hold")
			cmd.Env = append(cmd.Env, "ORGIT_TEST_HELPER="+test.trap+"\necho ready >&3\nexec sleep 60")

			// A private descriptor stays open for the lifetime of the helper,
			// even after the parent exits. Git's output streams are all closed.
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := reader.Close(); err != nil {
					t.Error(err)
				}
				if err := writer.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
					t.Error(err)
				}
			})
			cmd.ExtraFiles = []*os.File{writer}
			if err := reader.SetReadDeadline(time.Now().Add(6 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if t.Failed() {
					if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
						t.Error(err)
					}
				}
			}()
			pipe := bufio.NewReader(reader)
			if line, err := pipe.ReadString('\n'); line != "ready\n" || err != nil {
				t.Fatalf("waiting for helper: %q, %v", line, err)
			}
			cancel()
			if err := cmd.Wait(); err == nil {
				t.Fatal("expected the interrupted command to fail")
			}
			if _, err := pipe.ReadByte(); err != io.EOF {
				t.Fatalf("helper kept its descriptor open after cancellation: %v", err)
			}
		})
	}
}

func TestSyncCommandHasNoControllingTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := syncGitCommand(ctx, "", "-c", `alias.checktty=!if (exec </dev/tty) 2>/dev/null; then exit 1; fi`, "checktty")
	if err := cmd.Run(); err != nil {
		t.Fatalf("sync command could open the terminal: %v", err)
	}
}

func TestSyncReportsGitCredentialError(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("SSH_ASKPASS", "")
	t.Setenv("LC_ALL", "C")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c := getCmdContext{
		workingDir: t.TempDir(),
		gitCommand: func(dir string, args ...string) *exec.Cmd {
			cmd := syncGitCommand(ctx, dir, args...)
			cmd.Stdin = strings.NewReader("protocol=https\nhost=example.invalid\n\n")
			return cmd
		},
		stdout: io.Discard,
		stderr: io.Discard,
	}
	err := c.runGit("-c", "credential.helper=", "credential", "fill")
	if err == nil || !strings.Contains(err.Error(), "terminal prompts disabled") {
		t.Fatalf("expected Git's credential error, got %v", err)
	}
}
