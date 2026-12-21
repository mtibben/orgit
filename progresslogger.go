package main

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
)

const ansiSaveCursorPosition = "\033[s"
const ansiClearLine = "\033[u\033[K"

type progressLogger struct {
	workspace           string
	printer             *syncPrinter
	writerFor           func(localDir string) io.Writer
	logSyncedRepo       bool
	debug               bool
	logRealtimeProgress bool
	logInfo             bool

	mu                       sync.Mutex
	stats                    syncStats
	report                   *jsonReport
	activity                 string
	stateProgressLineRunning bool
}

func newSyncLogger(logLevel string, jsonOutput bool) *progressLogger {
	if !jsonOutput {
		return newProgressLogger(logLevel)
	}
	logger := newProgressLogger("quiet")
	logger.report = newJSONReport()
	return logger
}

func newProgressLogger(logLevel string) *progressLogger {
	switch logLevel {
	case "debug":
		logger := &progressLogger{
			printer: newSyncPrinter(os.Stderr),
			debug:   true,
			logInfo: true,
		}
		logger.writerFor = func(localDir string) io.Writer {
			return prefixer.New(os.Stderr, func() string {
				return prefix(logger.workspace, localDir)
			})
		}
		return logger
	case "verbose":
		return &progressLogger{
			printer:             newSyncPrinter(os.Stderr),
			writerFor:           func(localDir string) io.Writer { return io.Discard },
			logSyncedRepo:       true,
			logRealtimeProgress: true,
			logInfo:             true,
		}

	case "quiet":
		return &progressLogger{
			printer:   newSyncPrinter(os.Stderr),
			writerFor: func(localDir string) io.Writer { return io.Discard },
		}
	default:
		return &progressLogger{
			printer:             newSyncPrinter(os.Stderr),
			writerFor:           func(localDir string) io.Writer { return io.Discard },
			logRealtimeProgress: true,
			logInfo:             true,
		}
	}
}

func prefix(workspace, localDir string) string {
	relDir, err := filepath.Rel(workspace, localDir)
	if err != nil {
		relDir = localDir
	}
	return color.HiBlackString("%s ", relDir)
}

func (p *progressLogger) eventExecCmd(args []string, dir string) {
	if p.debug {
		w := p.writerFor(dir)
		fmt.Fprintln(w, color.CyanString("+ %s", gitCommandLine(args))) //nolint:errcheck // Debug output cannot determine the outcome of a Git operation.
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

func (s syncStats) unfinished() int {
	return s.total - s.processed() - s.skipped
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
		{s.unfinished(), "unfinished"},
	} {
		if outcome.count > 0 {
			fmt.Fprintf(&out, "  %d %s\n", outcome.count, outcome.label)
		}
	}
	return out.String()
}

func (p *progressLogger) addTotalToProgress(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.total += n
	p.printProgressLine()
}

func (p *progressLogger) record(counter *int, outcome, localDir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	*counter++
	if p.report != nil {
		p.report.Repositories = append(p.report.Repositories, jsonRepository{Path: localDir, Action: outcome})
		return
	}
	if p.logSyncedRepo {
		p.infoLocked(outcome + " " + localDir)
		return
	}
	p.printProgressLine()
}

func (p *progressLogger) eventArchivedRepo(localDir string) {
	p.record(&p.stats.archived, "archived", localDir)
}

func (p *progressLogger) eventSyncedRepoError(localDir string, err error) {
	if p.report != nil {
		p.record(&p.stats.failed, "failed", localDir)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.failed++
	p.infoLocked(err.Error())
}

func (p *progressLogger) eventUpdatedRepo(localDir string) {
	p.record(&p.stats.updated, "updated", localDir)
}

func (p *progressLogger) eventSkippedRepo(localDir string) {
	p.record(&p.stats.skipped, "skipped", localDir)
}

func (p *progressLogger) eventClonedRepo(localDir string) {
	p.record(&p.stats.cloned, "cloned", localDir)
}

func (p *progressLogger) endProgressLine(status string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.logInfo {
		clear := ""
		if p.stateProgressLineRunning {
			clear = ansiClearLine
		}
		p.printer.print(clear, p.stats.summary(status))
	}
	p.logRealtimeProgress = false
	p.stateProgressLineRunning = false
	p.activity = ""
}

func (p *progressLogger) setActivity(activity string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.activity = activity
}

func (p *progressLogger) reportActivity(elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activity != "" {
		p.infoLocked(fmt.Sprintf("%s (%s elapsed)", p.activity, elapsed.Round(time.Second)))
	}
}

func (p *progressLogger) info(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.infoLocked(s)
}

func (p *progressLogger) infoLocked(s string) {
	if !p.logInfo {
		return
	}

	firstChar := ""
	lastChar := ""
	if p.stateProgressLineRunning {
		firstChar = ansiClearLine
		lastChar = ansiSaveCursorPosition
	}
	p.printer.printf("%s%s\n%s", firstChar, s, lastChar)
	p.printProgressLine()
}

func (p *progressLogger) printProgressLine() {
	if !p.logRealtimeProgress {
		return
	}
	s := p.stats
	total := s.total - s.skipped
	if total == 0 {
		if p.stateProgressLineRunning {
			p.printer.print(ansiClearLine)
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
	p.printer.print(firstChar, line)
}
