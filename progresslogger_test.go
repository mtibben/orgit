package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProgressWhileListingAndAfterCompletion(t *testing.T) {
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	logger.setActivity("Listing repositories")
	logger.reportActivity(15 * time.Second)
	if got := out.String(); got != "Listing repositories (15s elapsed)\n" {
		t.Errorf("progress before first repository = %q", got)
	}
	logger.addTotalToProgress(3)
	logger.eventUpdatedRepo("project")
	logger.eventSyncedRepoError("repo", errors.New("fetch failed"))
	if !strings.Contains(out.String(), "2/3 (1 failed)") {
		t.Errorf("missing progress after error: %q", out.String())
	}
	logger.eventSyncedRepoError("repo", errors.New("clone failed"))
	logger.endProgressLine("incomplete")
	if !strings.HasSuffix(out.String(), "Sync incomplete: 3 repositories\n  1 updated\n  2 failed\n") {
		t.Errorf("unexpected final progress: %q", out.String())
	}
	out.Reset()
	logger.info("finished")
	if got := out.String(); got != "finished\n" {
		t.Errorf("progress line reappeared after completion: %q", got)
	}
}

func TestQuietSyncSuppressesProgress(t *testing.T) {
	var out bytes.Buffer
	logger := newProgressLogger("quiet")
	logger.printer = newSyncPrinter(&out)
	logger.setActivity("Listing")
	logger.reportActivity(time.Minute)
	logger.addTotalToProgress(1)
	logger.eventClonedRepo("project")
	logger.endProgressLine("complete")
	if out.Len() != 0 {
		t.Errorf("quiet sync wrote %q", out.String())
	}
}

func TestJSONSyncSuppressesOnlyItsOwnDebugOutput(t *testing.T) {
	text := newSyncLogger("debug", false)
	json := newSyncLogger("debug", true)
	var output bytes.Buffer
	text.writerFor = func(string) io.Writer { return &output }
	json.writerFor = text.writerFor
	json.eventExecCmd([]string{"fetch"}, "project")
	text.eventExecCmd([]string{"status"}, "project")
	if got := output.String(); strings.Contains(got, "fetch") || !strings.Contains(got, "git status") {
		t.Fatalf("unexpected debug output %q", got)
	}
}

func TestDebugSummaryWithoutLiveProgress(t *testing.T) {
	var out bytes.Buffer
	logger := newProgressLogger("debug")
	logger.printer = newSyncPrinter(&out)
	logger.addTotalToProgress(1)
	logger.eventUpdatedRepo("existing")
	logger.endProgressLine("complete")
	if got := out.String(); got != "Sync complete: 1 repository\n  1 updated\n" {
		t.Errorf("unexpected debug summary: %q", got)
	}
}

func TestProgressSeparatesSkippedAndUnfinished(t *testing.T) {
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	logger.addTotalToProgress(4)
	logger.eventClonedRepo("new")
	logger.eventArchivedRepo("old")
	logger.eventSkippedRepo("skip")
	if !strings.HasSuffix(out.String(), "2/3 (1 skipped, 1 archived)") {
		t.Errorf("expected two finished operations and one pending, got %q", out.String())
	}
	logger.endProgressLine("cancelled")
	want := "Sync cancelled: 4 repositories\n  1 cloned\n  1 skipped\n  1 archived\n  1 unfinished\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("expected %q, got %q", want, out.String())
	}
}

func TestProgressConcurrentOutcomes(t *testing.T) {
	var out bytes.Buffer
	logger := newProgressLogger("info")
	logger.printer = newSyncPrinter(&out)
	var wg sync.WaitGroup
	for range 20 {
		logger.addTotalToProgress(5)
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.eventClonedRepo("new")
			logger.eventUpdatedRepo("current")
			logger.eventSkippedRepo("skip")
			logger.eventArchivedRepo("old")
			logger.eventSyncedRepoError("repo", errors.New("failed"))
		}()
	}
	wg.Wait()
	logger.endProgressLine("incomplete")
	want := "Sync incomplete: 100 repositories\n  20 cloned\n  20 updated\n  20 skipped\n  20 archived\n  20 failed\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("expected %q, got %q", want, out.String())
	}
}
