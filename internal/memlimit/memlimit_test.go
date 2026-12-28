package memlimit

import (
	"cmp"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyFollowsTheContainerLimit(t *testing.T) {
	tests := []struct {
		name string
		file string // contents of memory.max; empty means there is no such file
		set  int64  // the limit GOMEMLIMIT gave the runtime; 0 means none
		want int64  // 0 means the runtime's own limit is left alone
	}{
		{name: "a limited container", file: "67108864\n", want: 57042480},
		{name: "an unlimited container", file: "max\n"},
		{name: "no cgroup file, as on Windows and macOS"},
		{name: "a file that is not a number", file: "lots\n"},
		{name: "a zero limit", file: "0\n"},
		{name: "an operator's own limit wins", file: "67108864\n", set: 40 << 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "memory.max")
			if tc.file != "" {
				require.NoError(t, os.WriteFile(path, []byte(tc.file), 0o600))
			}
			current := cmp.Or(tc.set, math.MaxInt64)

			var got int64
			apply(path, func(limit int64) int64 {
				if limit >= 0 {
					got = limit
				}
				return current
			})

			require.Equal(t, tc.want, got)
		})
	}
}

// Apply must keep a limit the runtime already has, whatever the machine running this allows.
func TestApplyKeepsALimitTheRuntimeAlreadyHas(t *testing.T) {
	const own = 1 << 40
	before := debug.SetMemoryLimit(own)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })

	Apply()

	require.Equal(t, int64(own), debug.SetMemoryLimit(-1))
}
