package memlimit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyFollowsTheContainerLimit(t *testing.T) {
	tests := []struct {
		name string
		file string // contents of memory.max; empty means there is no such file
		env  string // GOMEMLIMIT
		want int64  // 0 means the runtime's own limit is left alone
	}{
		{name: "a limited container", file: "67108864\n", want: 57042480},
		{name: "an unlimited container", file: "max\n"},
		{name: "no cgroup file, as on Windows and macOS"},
		{name: "a file that is not a number", file: "lots\n"},
		{name: "a zero limit", file: "0\n"},
		{name: "an operator's own limit wins", file: "67108864\n", env: "40MiB"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "memory.max")
			if tc.file != "" {
				require.NoError(t, os.WriteFile(path, []byte(tc.file), 0o600))
			}
			t.Setenv("GOMEMLIMIT", tc.env)

			var got int64
			apply(path, func(limit int64) int64 { got = limit; return 0 })

			require.Equal(t, tc.want, got)
		})
	}
}
