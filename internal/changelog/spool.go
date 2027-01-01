package changelog

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
)

const (
	// spoolMemory is how much of one spool is held in memory. Past it the records go to a file, so a
	// save of any size costs the server the same memory as a small one.
	spoolMemory = 1 << 20
	// spoolHeader is a record's tag and length, four bytes each.
	spoolHeader = 8
	// spoolBuffer is the most a file write or read buffers.
	spoolBuffer = 64 << 10
)

// spool is an append-only run of tagged records, in memory while small and in a temporary file once
// it is not. Write it, seal it, then read it: after seal any number of readers may run at once.
type spool struct {
	// limit is how many bytes stay in memory. Never zero.
	limit int
	mem   []byte
	file  *os.File
	out   *bufio.Writer
	size  int64
	// noFile is set when no temporary file could be made, and keeps everything in memory.
	noFile bool
	// create makes the temporary file. A test replaces it.
	create func() (*os.File, error)
}

func newSpool() *spool {
	return &spool{limit: spoolMemory, create: func() (*os.File, error) { return os.CreateTemp("", "supatype-changes-*") }}
}

// add appends one record.
func (s *spool) add(tag int, rec []byte) error {
	if len(rec) > math.MaxUint32 || tag < 0 || tag > math.MaxUint32 {
		return fmt.Errorf("a change of %d bytes is too large to hold", len(rec))
	}
	if s.file == nil && !s.noFile && len(s.mem)+spoolHeader+len(rec) > s.limit {
		if err := s.spill(); err != nil {
			return err
		}
	}
	var head [spoolHeader]byte
	binary.BigEndian.PutUint32(head[:4], uint32(tag))      // #nosec G115 -- bounded above
	binary.BigEndian.PutUint32(head[4:], uint32(len(rec))) // #nosec G115 -- bounded above
	s.size += int64(spoolHeader + len(rec))
	if s.file == nil {
		s.mem = append(append(s.mem, head[:]...), rec...)
		return nil
	}
	if _, err := s.out.Write(head[:]); err != nil {
		return writeError(err)
	}
	if _, err := s.out.Write(rec); err != nil {
		return writeError(err)
	}
	return nil
}

// spill moves what is in memory to a file. With nowhere to write one, the records stay in memory,
// which is how every save was held before there was a file, and the log says so.
func (s *spool) spill() error {
	f, err := s.create()
	if err != nil {
		s.noFile = true
		Log().WithError(err).Warn("could not make a temporary file for a large save, so it is held in memory")
		return nil
	}
	// Unlinked at once where the system allows it, so a process that is killed leaves nothing behind.
	// Windows refuses while the file is open, and close removes it there.
	_ = os.Remove(f.Name())
	s.file, s.out = f, bufio.NewWriterSize(f, spoolBuffer)
	if _, err := s.out.Write(s.mem); err != nil {
		return writeError(err)
	}
	s.mem = nil
	return nil
}

// writeError names the directory, since a full one holds every later change back until there is room.
func writeError(err error) error {
	return fmt.Errorf("writing a large save to the temporary directory %s: %w", os.TempDir(), err)
}

// seal finishes writing, so the records can be read.
func (s *spool) seal() error {
	if s.out == nil {
		return nil
	}
	if err := s.out.Flush(); err != nil {
		return writeError(err)
	}
	return nil
}

// read hands fn each record between two offsets whose tag want accepts, in the order written. A nil
// want accepts every record. fn may keep the bytes it is given.
func (s *spool) read(from, to int64, want func(tag int) bool, fn func(tag int, rec []byte) error) error {
	var src io.ReaderAt = bytes.NewReader(s.mem)
	if s.file != nil {
		src = s.file
	}
	r := bufio.NewReaderSize(io.NewSectionReader(src, from, to-from), int(min(to-from, spoolBuffer)))
	var head [spoolHeader]byte
	for at := from; at < to; {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return fmt.Errorf("reading changes back: %w", err)
		}
		tag, n := int(binary.BigEndian.Uint32(head[:4])), int(binary.BigEndian.Uint32(head[4:]))
		at += int64(spoolHeader + n)
		if want != nil && !want(tag) {
			if _, err := r.Discard(n); err != nil {
				return fmt.Errorf("reading changes back: %w", err)
			}
			continue
		}
		rec := make([]byte, n)
		if _, err := io.ReadFull(r, rec); err != nil {
			return fmt.Errorf("reading changes back: %w", err)
		}
		if err := fn(tag, rec); err != nil {
			return err
		}
	}
	return nil
}

// close releases the memory and the file. Closing twice is fine.
func (s *spool) close() {
	s.mem = nil
	if s.file == nil {
		return
	}
	_ = s.file.Close()
	_ = os.Remove(s.file.Name())
	s.file, s.out = nil, nil
}
