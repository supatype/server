package deno

import (
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func linesOf(r io.Reader) []string {
	var got []string
	eachLine(r, func(line string) { got = append(got, line) })
	return got
}

func TestEachLineReadsEveryLineWithoutItsEnding(t *testing.T) {
	want := []string{"one", "", "three", "no ending"}
	if got := linesOf(strings.NewReader("one\n\r\nthree\r\nno ending")); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestEachLineCutsALongLineAndReadsOn(t *testing.T) {
	long := strings.Repeat("x", 3*maxLogLine+7)
	got := linesOf(iotest.HalfReader(strings.NewReader(long + "\nafter\n")))
	if len(got) != 2 || got[0] != long[:maxLogLine] || got[1] != "after" {
		t.Fatalf("got %d lines, the last %q; want the start of the long line, then \"after\"", len(got), got[len(got)-1])
	}
}

func TestEachLineEndsWithinALongLine(t *testing.T) {
	got := linesOf(strings.NewReader(strings.Repeat("x", 2*maxLogLine+1)))
	if len(got) != 1 || len(got[0]) != maxLogLine {
		t.Fatalf("got %d lines", len(got))
	}
}

func TestAWorkerThatPrintsAVeryLongLineIsReadToTheEnd(t *testing.T) {
	m := &Manager{}
	r, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, strings.Repeat("x", 200*1024)+"\nstill here\n")
		_ = w.Close()
		written <- err
	}()
	m.drain(r, strings.NewReader(""), "", func() {})
	_ = r.Close()
	if err := <-written; err != nil {
		t.Fatalf("the worker's write was cut off: %v", err)
	}
}
