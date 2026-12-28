package memlimit

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTheContainerLimitIsReadFromItsFile(t *testing.T) {
	for _, tc := range []struct {
		file string
		want int64
		ok   bool
	}{
		{file: "67108864\n", want: 64 << 20, ok: true},
		{file: "max\n"},
		{file: ""},
		{file: "lots\n"},
		{file: "0\n"},
	} {
		path := filepath.Join(t.TempDir(), "memory.max")
		if tc.file != "" {
			if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, ok := limitAt(path); got != tc.want || ok != tc.ok {
			t.Errorf("%q = %d, %v", tc.file, got, ok)
		}
	}
}

func TestTheContainerWithoutAFileHasNoLimit(t *testing.T) {
	if limit, ok := Container(); ok && limit <= 0 {
		t.Errorf("a limit of %d", limit)
	}
}
