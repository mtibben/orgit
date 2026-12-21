package cmd

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mtibben/orgit/syncprinter"
)

func TestProgressWhileListingAndAfterCompletion(t *testing.T) {
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	logger.SetActivity("Listing repositories")
	logger.ReportActivity(15 * time.Second)
	if got := out.String(); got != "Listing repositories (15s elapsed)\n" {
		t.Errorf("progress before first repository = %q", got)
	}
	logger.AddTotalToProgress(3)
	logger.EventUpdatedRepo("project")
	logger.EventSyncedRepoError(errors.New("fetch failed"))
	if !strings.Contains(out.String(), "2/3 (1 failed)") {
		t.Errorf("missing progress after error: %q", out.String())
	}
	logger.EventSyncedRepoError(errors.New("clone failed"))
	logger.EndProgressLine("incomplete")
	if !strings.HasSuffix(out.String(), "Sync incomplete: 3 repositories\n  1 updated\n  2 failed\n") {
		t.Errorf("unexpected final progress: %q", out.String())
	}
	out.Reset()
	logger.Info("finished")
	if got := out.String(); got != "finished\n" {
		t.Errorf("progress line reappeared after completion: %q", got)
	}
}

func TestQuietSyncSuppressesProgress(t *testing.T) {
	var out bytes.Buffer
	logger := NewProgressLogger("quiet")
	logger.Printer = syncprinter.NewPrinter(&out)
	logger.SetActivity("Listing")
	logger.ReportActivity(time.Minute)
	logger.AddTotalToProgress(1)
	logger.EventClonedRepo("project")
	logger.EndProgressLine("complete")
	if out.Len() != 0 {
		t.Errorf("quiet sync wrote %q", out.String())
	}
}

func TestDebugSummaryWithoutLiveProgress(t *testing.T) {
	var out bytes.Buffer
	logger := NewProgressLogger("debug")
	logger.Printer = syncprinter.NewPrinter(&out)
	logger.AddTotalToProgress(1)
	logger.EventUpdatedRepo("existing")
	logger.EndProgressLine("complete")
	if got := out.String(); got != "Sync complete: 1 repository\n  1 updated\n" {
		t.Errorf("unexpected debug summary: %q", got)
	}
}

func TestProgressSeparatesSkippedAndUnfinished(t *testing.T) {
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	logger.AddTotalToProgress(4)
	logger.EventClonedRepo("new")
	logger.EventArchivedRepo("old")
	logger.EventSkippedRepo("skip")
	if !strings.HasSuffix(out.String(), "2/3 (1 skipped, 1 archived)") {
		t.Errorf("expected two finished operations and one pending, got %q", out.String())
	}
	logger.EndProgressLine("cancelled")
	want := "Sync cancelled: 4 repositories\n  1 cloned\n  1 skipped\n  1 archived\n  1 unfinished\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("expected %q, got %q", want, out.String())
	}
}

func TestProgressConcurrentOutcomes(t *testing.T) {
	var out bytes.Buffer
	logger := NewProgressLogger("info")
	logger.Printer = syncprinter.NewPrinter(&out)
	var wg sync.WaitGroup
	for range 20 {
		logger.AddTotalToProgress(5)
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.EventClonedRepo("new")
			logger.EventUpdatedRepo("current")
			logger.EventSkippedRepo("skip")
			logger.EventArchivedRepo("old")
			logger.EventSyncedRepoError(errors.New("failed"))
		}()
	}
	wg.Wait()
	logger.EndProgressLine("incomplete")
	want := "Sync incomplete: 100 repositories\n  20 cloned\n  20 updated\n  20 skipped\n  20 archived\n  20 failed\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("expected %q, got %q", want, out.String())
	}
}
