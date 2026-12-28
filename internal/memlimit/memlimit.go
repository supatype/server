// Package memlimit tells the Go runtime how much memory its container may use.
package memlimit

import (
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

// cgroupLimitPath is where Linux (cgroup v2) states the container's memory limit, in bytes or "max".
const cgroupLimitPath = "/sys/fs/cgroup/memory.max"

// percentOfLimit leaves the rest for what the Go limit does not count, such as the pages of the
// binary itself.
const percentOfLimit = 85

// Apply sets the Go memory limit from the container's. Without one the collector lets the heap
// double between runs whatever the container allows, so a busy server in a small container grows
// until the kernel kills it. A limit already set with GOMEMLIMIT is kept.
func Apply() { apply(cgroupLimitPath, debug.SetMemoryLimit) }

func apply(path string, set func(int64) int64) {
	if set(-1) != math.MaxInt64 { // -1 only reports the limit, which starts at MaxInt64
		return
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- a fixed path, a parameter only for the test
	if err != nil {
		return
	}
	limit, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || limit <= 0 {
		return
	}
	set(limit / 100 * percentOfLimit)
}
