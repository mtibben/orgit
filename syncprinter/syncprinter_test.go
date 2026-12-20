package syncprinter

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConcurrentWritesStayIntact(t *testing.T) {
	var output bytes.Buffer
	printer := NewPrinter(&output)
	var wg sync.WaitGroup
	var want []string
	for i := range 30 {
		line := fmt.Sprintf("repository-%02d", i)
		want = append(want, line)
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 3 {
			case 0:
				printer.Println(line)
			case 1:
				printer.Print(line + "\n")
			case 2:
				printer.Printf("%s\n", line)
			}
		}()
	}
	wg.Wait()
	got := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got lines %q, want %q", got, want)
	}
}
