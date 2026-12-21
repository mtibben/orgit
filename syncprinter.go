package main

import (
	"fmt"
	"io"
	"sync"
)

type syncPrinter struct {
	w           io.Writer
	outputMutex sync.Mutex
}

func newSyncPrinter(w io.Writer) *syncPrinter {
	return &syncPrinter{
		w: w,
	}
}

func (p *syncPrinter) println(a ...any) {
	p.outputMutex.Lock()
	defer p.outputMutex.Unlock()
	fmt.Fprintln(p.w, a...) //nolint:errcheck // Progress on stderr is best effort.
}

func (p *syncPrinter) print(a ...any) {
	p.outputMutex.Lock()
	defer p.outputMutex.Unlock()
	fmt.Fprint(p.w, a...) //nolint:errcheck // Progress on stderr is best effort.
}

func (p *syncPrinter) printf(format string, a ...any) {
	p.outputMutex.Lock()
	defer p.outputMutex.Unlock()
	fmt.Fprintf(p.w, format, a...) //nolint:errcheck // Progress on stderr is best effort.
}
