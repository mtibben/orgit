package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egymgmbh/go-prefix-writer/prefixer"
	"github.com/fatih/color"
	"github.com/mtibben/orgit/syncprinter"
)

const ansiSaveCursorPosition = "\033[s"
const ansiClearLine = "\033[u\033[K"

type ProgressLogger struct {
	Printer             *syncprinter.Printer
	WriterFor           func(localDir string) io.Writer
	LogSyncedRepo       bool
	LogExecCmd          bool
	LogRealtimeProgress bool
	LogInfo             bool

	mu                       sync.Mutex
	stats                    syncStats
	activity                 string
	stateProgressLineRunning bool
}

func NewProgressLogger(logLevel string) *ProgressLogger {
	switch logLevel {
	case "debug":
		return &ProgressLogger{
			Printer:    syncprinter.NewPrinter(os.Stderr),
			LogExecCmd: true,
			WriterFor: func(localDir string) io.Writer {
				return prefixer.New(os.Stderr, func() string {
					return prefix(localDir)
				})
			},
			LogInfo: true,
		}
	case "verbose":
		return &ProgressLogger{
			Printer:             syncprinter.NewPrinter(os.Stderr),
			WriterFor:           func(localDir string) io.Writer { return io.Discard },
			LogSyncedRepo:       true,
			LogRealtimeProgress: true,
			LogInfo:             true,
		}

	case "quiet":
		return &ProgressLogger{
			Printer:   syncprinter.NewPrinter(os.Stderr),
			WriterFor: func(localDir string) io.Writer { return io.Discard },
		}
	default:
		return &ProgressLogger{
			Printer:             syncprinter.NewPrinter(os.Stderr),
			WriterFor:           func(localDir string) io.Writer { return io.Discard },
			LogRealtimeProgress: true,
			LogInfo:             true,
		}
	}
}

func prefix(localDir string) string {
	relDir, _ := filepath.Rel(getWorkspaceDir(), localDir)
	return color.HiBlackString("%s ", relDir)
}

func (p *ProgressLogger) EventExecCmd(cmd, dir string) {
	if p.LogExecCmd {
		w := p.WriterFor(dir)
		fmt.Fprintln(w, color.CyanString("+ %s", cmd))
	}
}

// All counts and progress output share the logger mutex so each line
// describes a consistent snapshot, even when several workers finish at once.
type syncStats struct {
	total, cloned, updated, skipped, archived, failed int
}

func (s syncStats) processed() int {
	return s.cloned + s.updated + s.archived + s.failed
}

func (s syncStats) summary(status string) string {
	unit := "repositories"
	if s.total == 1 {
		unit = "repository"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Sync %s: %d %s\n", status, s.total, unit)
	for _, outcome := range []struct {
		count int
		label string
	}{
		{s.cloned, "cloned"},
		{s.updated, "updated"},
		{s.skipped, "skipped"},
		{s.archived, "archived"},
		{s.failed, "failed"},
		{s.total - s.processed() - s.skipped, "unfinished"},
	} {
		if outcome.count > 0 {
			fmt.Fprintf(&out, "  %d %s\n", outcome.count, outcome.label)
		}
	}
	return out.String()
}

func (p *ProgressLogger) AddTotalToProgress(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.total += n
	p.printProgressLine()
}

func (p *ProgressLogger) record(counter *int, outcome, localDir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	*counter++
	if p.LogSyncedRepo {
		p.info(outcome + " " + localDir)
		return
	}
	p.printProgressLine()
}

func (p *ProgressLogger) EventArchivedRepo(localDir string) {
	p.record(&p.stats.archived, "archived", localDir)
}

func (p *ProgressLogger) EventSyncedRepoError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.failed++
	p.info(err.Error())
}

func (p *ProgressLogger) EventUpdatedRepo(localDir string) {
	p.record(&p.stats.updated, "updated", localDir)
}

func (p *ProgressLogger) EventSkippedRepo(localDir string) {
	p.record(&p.stats.skipped, "skipped", localDir)
}

func (p *ProgressLogger) EventClonedRepo(localDir string) {
	p.record(&p.stats.cloned, "cloned", localDir)
}

func (p *ProgressLogger) EndProgressLine(status string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.LogInfo {
		clear := ""
		if p.stateProgressLineRunning {
			clear = ansiClearLine
		}
		p.Printer.Print(clear, p.stats.summary(status))
	}
	p.LogRealtimeProgress = false
	p.stateProgressLineRunning = false
	p.activity = ""
}

func (p *ProgressLogger) SetActivity(activity string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.activity = activity
}

func (p *ProgressLogger) ReportActivity(elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activity != "" {
		p.info(fmt.Sprintf("%s (%s elapsed)", p.activity, elapsed.Round(time.Second)))
	}
}

func (p *ProgressLogger) Info(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.info(s)
}

func (p *ProgressLogger) info(s string) {
	if !p.LogInfo {
		return
	}

	firstChar := ""
	lastChar := ""
	if p.stateProgressLineRunning {
		firstChar = ansiClearLine
		lastChar = ansiSaveCursorPosition
	}
	p.Printer.Printf("%s%s\n%s", firstChar, s, lastChar)
	p.printProgressLine()
}

func (p *ProgressLogger) printProgressLine() {
	if !p.LogRealtimeProgress {
		return
	}
	s := p.stats
	total := s.total - s.skipped
	if total == 0 {
		if p.stateProgressLineRunning {
			p.Printer.Print(ansiClearLine)
			p.stateProgressLineRunning = false
		}
		return
	}
	firstChar := ansiClearLine
	if !p.stateProgressLineRunning {
		firstChar = ansiSaveCursorPosition
	}
	p.stateProgressLineRunning = true
	var details []string
	if s.skipped > 0 {
		details = append(details, fmt.Sprintf("%d skipped", s.skipped))
	}
	if s.archived > 0 {
		details = append(details, fmt.Sprintf("%d archived", s.archived))
	}
	if s.failed > 0 {
		details = append(details, fmt.Sprintf("%d failed", s.failed))
	}
	line := fmt.Sprintf("Syncing repos... %d/%d", s.processed(), total)
	if len(details) > 0 {
		line += " (" + strings.Join(details, ", ") + ")"
	}
	p.Printer.Print(firstChar, line)
}
