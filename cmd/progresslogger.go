package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

	statsTotal           atomic.Int32
	statsComplete        atomic.Int32
	statsIgnored         atomic.Int32
	statsIgnoredArchived atomic.Int32
	statsErrors          atomic.Int32
	statsArchived        atomic.Int32

	mu                       sync.Mutex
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

func (p *ProgressLogger) AddTotalToProgress(n int32) {
	p.statsTotal.Add(n)
	p.PrintProgressLine()
}

func (p *ProgressLogger) EventArchivedRepo(localDir string) {
	p.statsArchived.Add(1)
	if p.LogSyncedRepo {
		p.Info("archived " + localDir)
		return
	}
	p.PrintProgressLine()
}

func (p *ProgressLogger) EventSyncedRepoError(localDir string) {
	p.statsErrors.Add(1)
}

func (p *ProgressLogger) EventUpdatedRepo(localDir string) {
	p.statsComplete.Add(1)
	if p.LogSyncedRepo {
		p.Info("updated " + localDir)
		return
	}
	p.PrintProgressLine()
}

func (p *ProgressLogger) EventSkippedRepo(localDir string) {
	p.statsComplete.Add(1)
	if p.LogSyncedRepo {
		p.Info("skipped " + localDir)
		return
	}
	p.PrintProgressLine()
}

func (p *ProgressLogger) EventIgnoredRepo(localDir string) {
	p.statsIgnored.Add(1)
	p.PrintProgressLine()
}

func (p *ProgressLogger) EventIgnoredArchivedRepo(localDir string) {
	p.statsIgnoredArchived.Add(1)
	p.statsTotal.Add(-1)
	p.PrintProgressLine()
}

func (p *ProgressLogger) EventClonedRepo(localDir string) {
	p.statsComplete.Add(1)
	if p.LogSyncedRepo {
		p.Info("cloned " + localDir)
		return
	}
	p.PrintProgressLine()
}

func (p *ProgressLogger) EndProgressLine(doneMsg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.printProgressLine(" " + doneMsg + "\n")
	p.LogRealtimeProgress = false
	p.stateProgressLineRunning = false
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
	p.printProgressLine("")
}

func (p *ProgressLogger) PrintProgressLine() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.printProgressLine("")
}

func (p *ProgressLogger) printProgressLine(suffix string) {
	if p.LogRealtimeProgress {
		total := p.statsTotal.Load()
		if total > 0 || p.stateProgressLineRunning {
			firstChar := ansiClearLine
			if !p.stateProgressLineRunning {
				firstChar = ansiSaveCursorPosition
			}
			p.stateProgressLineRunning = true
			p.Printer.Printf("%sSyncing repos... %d/%d%s%s", firstChar, p.statsComplete.Load(), total, p.statsStr(), suffix)
		}
	}
}

func (p *ProgressLogger) statsStr() string {
	stats := []string{}

	numArchived := p.statsArchived.Load()
	if numArchived >= 1 {
		stats = append(stats, fmt.Sprintf("%d archived", numArchived))
	}
	numErrors := p.statsErrors.Load()
	if numErrors == 1 {
		stats = append(stats, "1 error")
	} else if numErrors > 1 {
		stats = append(stats, fmt.Sprintf("%d errors", numErrors))
	}

	if len(stats) > 0 {
		return fmt.Sprintf(" (%s)", strings.Join(stats, ", "))
	}
	return ""
}
