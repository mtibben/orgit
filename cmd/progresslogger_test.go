package cmd

import (
	"bytes"
	"strings"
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
	logger.EventSyncedRepoError("failed")
	logger.Info("fetch failed")
	if !strings.Contains(out.String(), "1/3 (1 error)") {
		t.Errorf("missing progress after error: %q", out.String())
	}
	logger.EventSyncedRepoError("other")
	logger.EndProgressLine("incomplete")
	if !strings.HasSuffix(out.String(), "1/3 (2 errors) incomplete\n") {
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
	logger.EndProgressLine("done")
	if out.Len() != 0 {
		t.Errorf("quiet sync wrote %q", out.String())
	}
}
