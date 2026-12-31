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

func TestAPartIsOfWhatIsLeftAndHeldBetweenItsBounds(t *testing.T) {
	const mib = 1 << 20
	for name, tc := range map[string]struct {
		limit   int64
		limited bool
		want    int64
	}{
		"a part of the rest":      {limit: 64 * mib, limited: true, want: 4 * mib},
		"never under the floor":   {limit: 16 * mib, limited: true, want: 2 * mib},
		"never over the most":     {limit: 4096 * mib, limited: true, want: 64 * mib},
		"the most with no limit":  {want: 64 * mib},
		"a limit that is not one": {limit: 64 * mib, want: 64 * mib},
	} {
		if got := Part(tc.limit, tc.limited, 32*mib, 8, 2*mib, 64*mib); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}
