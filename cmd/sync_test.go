package cmd

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHasAlreadyProcessedRepo(t *testing.T) {
	tidyAction := TidyAction{
		remoteRepos: []string{
			"gitlab.com/example/path1/path2",
		},
	}

	tests := []struct {
		filename string
		expected bool
	}{
		{"gitlab.com/example/path1/path2/path3", true},
		{"gitlab.com/example/path1/path2other", false},
		{"gitlab.com/example/path1/path2.git", false},
		{"gitlab.com/example/path1/path2", true},
		{"gitlab.com/example/path1.git", false},
		{"gitlab.com/example/path1", false},
		{"github.com/example", false},
		{"github.com", false},
	}

	for _, test := range tests {
		result := tidyAction.HasAlreadyProcessedRepo(test.filename)
		if result != test.expected {
			t.Errorf("HasAlreadyProcessedRepo(%s) returned %v, expected %v", test.filename, result, test.expected)
		}
	}
}

func TestSyncUnknownHost(t *testing.T) {
	done := make(chan error, 1)
	go func() {
		done <- doSync(context.Background(), "unknown.invalid/group", false, false, false, false, NewProgressLogger("info"))
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "GITLAB_HOSTS") {
			t.Fatalf("expected a GitLab configuration hint, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sync hung on an unknown host")
	}
}
