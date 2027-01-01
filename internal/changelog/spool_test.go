package changelog

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// smallSpool keeps limit bytes in memory and makes its files in a directory of its own.
func smallSpool(t *testing.T, limit int) (*spool, string) {
	t.Helper()
	dir := t.TempDir()
	s := newSpool()
	s.limit = limit
	s.create = func() (*os.File, error) { return os.CreateTemp(dir, "spool-*") }
	t.Cleanup(s.close)
	return s, dir
}

func fill(t *testing.T, s *spool, n int) {
	t.Helper()
	for i := range n {
		if err := s.add(i%3, fmt.Appendf(nil, "record %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.seal(); err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, s *spool, from, to int64, want func(int) bool) []string {
	t.Helper()
	var out []string
	err := s.read(from, to, want, func(tag int, rec []byte) error {
		out = append(out, fmt.Sprintf("%d:%s", tag, rec))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestASpoolReadsBackTheSameFromMemoryAndFromAFile(t *testing.T) {
	inMemory, _ := smallSpool(t, 1<<20)
	onDisk, _ := smallSpool(t, 64)
	fill(t, inMemory, 50)
	fill(t, onDisk, 50)
	if inMemory.file != nil || onDisk.file == nil || onDisk.mem != nil {
		t.Fatal("only the small limit should have gone to a file")
	}
	want := readAll(t, inMemory, 0, inMemory.size, nil)
	got := readAll(t, onDisk, 0, onDisk.size, nil)
	if len(want) != 50 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("file:   %v\nmemory: %v", got, want)
	}
	ones := readAll(t, onDisk, 0, onDisk.size, func(tag int) bool { return tag == 1 })
	if len(ones) != 17 || ones[1] != "1:record 4" {
		t.Fatalf("records with tag 1: %v", ones)
	}
}

func TestASpoolLeavesNoFileBehind(t *testing.T) {
	s, dir := smallSpool(t, 64)
	fill(t, s, 50)
	s.close()
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 0 {
		t.Fatalf("files left: %v, %v", left, err)
	}
}

func TestASpoolWithNowhereToWriteStaysInMemory(t *testing.T) {
	s, _ := smallSpool(t, 64)
	s.create = func() (*os.File, error) { return nil, errors.New("read-only file system") }
	fill(t, s, 50)
	if got := readAll(t, s, 0, s.size, nil); len(got) != 50 {
		t.Fatalf("read %d of 50", len(got))
	}
}

func TestASpoolReportsAFileItCannotUse(t *testing.T) {
	s, _ := smallSpool(t, 64)
	fill(t, s, 50)
	_ = s.file.Close()
	err := s.read(0, s.size, nil, func(int, []byte) error { return nil })
	if err == nil {
		t.Fatal("a file that cannot be read must be an error, not an empty save")
	}
	if err := s.add(0, make([]byte, 2*spoolBuffer)); err == nil {
		t.Fatal("a write that fails, as on a full disk, must be an error")
	}
	if err := s.seal(); err == nil {
		t.Fatal("sealing what could not be written must be an error")
	}
}

func TestASpoolStopsAtTheReadersError(t *testing.T) {
	s, _ := smallSpool(t, 1<<20)
	fill(t, s, 5)
	stop := errors.New("stop")
	if err := s.read(0, s.size, nil, func(int, []byte) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("got %v", err)
	}
	if err := s.read(0, s.size+4, nil, func(int, []byte) error { return nil }); err == nil {
		t.Fatal("reading past the end must be an error")
	}
	if err := s.add(-1, nil); err == nil {
		t.Fatal("a tag below zero cannot be stored")
	}
}
