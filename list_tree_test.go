package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestListTree(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	for _, dir := range []string{
		"b.example.org/team/lib", "a.example.org/team-extra/lib",
		"a.example.org/team/api", "a.example.org/team/tools/cli",
		"a.example.org/team/tools/local/server", "a.example.org/team/tools/local/worker",
		"a.example.org/team/web app", "a.example.org/team/api/nested",
		"single", ".archive/b.example.org/team/old", ".trash/gone",
	} {
		writeFile(t, filepath.Join(w, dir, ".git", "HEAD"), "local")
	}
	writeFile(t, filepath.Join(w, "empty/notes"), "ignored")
	writeFile(t, filepath.Join(w, "linked/.git"), "gitdir: elsewhere")
	t.Setenv("PATH", t.TempDir()) // Rendering a tree never requires Git.

	const want = "a.example.org\n" +
		"├── team\n" +
		"│   ├── api\n" +
		"│   ├── tools\n" +
		"│   │   ├── cli\n" +
		"│   │   └── local\n" +
		"│   │       ├── server\n" +
		"│   │       └── worker\n" +
		"│   └── web app\n" +
		"└── team-extra\n" +
		"    └── lib\n" +
		"b.example.org\n" +
		"└── team\n" +
		"    └── lib\n" +
		"single\n"
	if got := rawListOutput(t, "--tree"); got != want {
		t.Errorf("got:\n%swant:\n%s", got, want)
	}
	archive := filepath.Join(w, ".archive")
	if got, want := rawListOutput(t, "--tree", "--archived", "--full-path"), archive+"\n└── b.example.org\n    └── team\n        └── old\n"; got != want {
		t.Errorf("archive tree = %q, want %q", got, want)
	}
}

func TestListTreeRepeatedGroupNames(t *testing.T) {
	entries := []listEntry{{dir: "a/team/api"}, {dir: "b/team/cli"}, {dir: "b/team/web"}}
	var out strings.Builder
	opts := listOptions{tree: true, fullPath: true}
	if err := opts.writeTree("work", entries, &out); err != nil {
		t.Fatal(err)
	}
	const want = "work\n├── a\n│   └── team\n│       └── api\n└── b\n    └── team\n        ├── cli\n        └── web\n"
	if got := out.String(); got != want {
		t.Errorf("got:\n%swant:\n%s", got, want)
	}
}

func TestListTreeStatusAndDirty(t *testing.T) {
	w := gitWorkspace(t)
	for _, dir := range []string{"org/clean/only", "org/mixed/api", "org/mixed/cli", "other/lib", ".archive/org/old"} {
		git(t, w, "init", "-b", "main", filepath.Join(w, dir))
	}
	if got := rawListOutput(t, "--tree", "--dirty", "--full-path"); got != "" {
		t.Errorf("clean workspace left empty branches: %q", got)
	}
	for _, name := range []string{"org/mixed/cli/file", "other/lib/file", ".archive/org/old/file"} {
		writeFile(t, filepath.Join(w, name), "new")
	}
	git(t, filepath.Join(w, "other/lib"), "add", "file")
	if got, want := rawListOutput(t, "--tree", "--dirty"), "org\n└── mixed\n    └── cli\nother\n└── lib\n"; got != want {
		t.Errorf("dirty tree = %q, want %q", got, want)
	}
	const header = "REPOSITORY BRANCH STATUS\n"
	if got, want := listOutput(t, "--tree", "--status", "--dirty"), header+"org\n└── mixed\n└── cli main 1 untracked\nother\n└── lib main 1 staged"; got != want {
		t.Errorf("dirty status tree = %q, want %q", got, want)
	}
	if got, want := listOutput(t, "--tree", "--status", "--dirty", "--archived", "--full-path"), header+filepath.Join(w, ".archive")+"\n└── org\n└── old main 1 untracked"; got != want {
		t.Errorf("archive status tree = %q, want %q", got, want)
	}

	// All hosts share the same column widths, including after a group row.
	out := rawListOutput(t, "--tree", "--status")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 9 {
		t.Fatalf("unexpected status tree:\n%s", out)
	}
	column := func(line, field string) int {
		t.Helper()
		before, _, found := strings.Cut(line, field)
		if !found {
			t.Fatalf("missing %q in %q", field, line)
		}
		return utf8.RuneCountInString(before)
	}
	for row, summary := range map[int]string{3: "clean", 5: "clean", 6: "1 untracked", 8: "1 staged"} {
		if column(lines[row], "main") != column(lines[0], "BRANCH") || column(lines[row], summary) != column(lines[0], "STATUS") {
			t.Fatalf("misaligned status tree:\n%s", out)
		}
	}
}

func TestListTreeEmptyAndWorkspaceRoot(t *testing.T) {
	w := t.TempDir()
	t.Setenv("ORGIT_WORKSPACE", w)
	if got := rawListOutput(t, "--tree", "--full-path"); got != "" {
		t.Errorf("empty workspace produced %q", got)
	}
	if got := listOutput(t, "--tree", "--archived", "--status"); got != "REPOSITORY BRANCH STATUS" {
		t.Errorf("empty archive produced %q", got)
	}
	writeFile(t, filepath.Join(w, ".git", "HEAD"), "local")
	if got := rawListOutput(t, "--tree"); got != ".\n" {
		t.Errorf("workspace checkout produced %q", got)
	}
	if got := rawListOutput(t, "--tree", "--full-path"); got != w+"\n" {
		t.Errorf("absolute workspace checkout produced %q", got)
	}
}

func TestListTreeQuotesControlCharacters(t *testing.T) {
	var out strings.Builder
	entries := []listEntry{{dir: "a\nb/two\tcolumns"}}
	if err := (listOptions{tree: true}).writeTree("", entries, &out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "\"a\\nb\"\n└── \"two\\tcolumns\"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestListTreeWriteError(t *testing.T) {
	w := t.TempDir()
	writeFile(t, filepath.Join(w, "team/project/.git/HEAD"), "local")
	if err := (listOptions{tree: true}).list(context.Background(), w, brokenOutput{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected output error, got %v", err)
	}
}

func TestListTreePartialFailureAndCancellation(t *testing.T) {
	w := gitWorkspace(t)
	writeFile(t, filepath.Join(w, "broken/group/project/.git/file"), "invalid")
	git(t, w, "init", "-b", "main", filepath.Join(w, "valid/project"))
	opts := listOptions{tree: true, status: true, fullPath: true}
	var out strings.Builder
	err := opts.list(context.Background(), w, &out)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(w, "broken/group/project")) {
		t.Fatalf("missing repository error: %v", err)
	}
	if strings.Contains(out.String(), "broken") || !strings.Contains(out.String(), "└── valid") || !strings.Contains(out.String(), "clean") {
		t.Errorf("unexpected partial output %q", out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out.Reset()
	if err := opts.list(ctx, w, &out); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Errorf("cancelled listing produced %q and %v", out.String(), err)
	}
}

func TestListTreeStatusAcrossWorkerBatches(t *testing.T) {
	w := gitWorkspace(t)
	const count = 20
	for i := 0; i < count; i++ {
		git(t, w, "init", "-b", "main", filepath.Join(w, fmt.Sprintf("team/project-%02d", i)))
	}
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	out := rawListOutput(t, "--tree", "--status")
	events, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(events), "\"event\":\"start\""); n != count {
		t.Errorf("started %d Git commands for %d repositories", n, count)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != count+2 {
		t.Fatalf("unexpected output: %q", out)
	}
	for i := range count {
		if !strings.Contains(lines[i+2], fmt.Sprintf("project-%02d", i)) {
			t.Errorf("entry %d out of order: %s", i, lines[i+2])
		}
	}
}

func BenchmarkListTree(b *testing.B) {
	entries := make([]listEntry, 10000)
	for i := range entries {
		entries[i].dir = fmt.Sprintf("example.org/team-%03d/project-%04d", i/100, i)
	}
	opts := listOptions{tree: true}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := opts.writeTree("", entries, io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStatusOutputFailure(t *testing.T) {
	w := gitWorkspace(t)
	git(t, w, "init", filepath.Join(w, "project"))
	for _, tree := range []bool{false, true} {
		err := (listOptions{status: true, tree: tree}).list(context.Background(), w, brokenOutput{})
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("tree=%t: expected write error, got %v", tree, err)
		}
	}
}
