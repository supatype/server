package memlimit

import (
	"math"
	"runtime/debug"
)

// percentOfLimit leaves the rest for what the Go limit does not count, such as the pages of the
// binary itself.
const percentOfLimit = 85

// Apply sets the Go memory limit from the container's. Without one the collector lets the heap
// double between runs whatever the container allows, so a busy server in a small container grows
// until the kernel kills it. A limit already set with GOMEMLIMIT is kept.
func Apply() { apply(containerFile, debug.SetMemoryLimit) }

func apply(path string, set func(int64) int64) {
	if set(-1) != math.MaxInt64 { // -1 only reports the limit, which starts at MaxInt64
		return
	}
	if limit, ok := limitAt(path); ok {
		set(limit / 100 * percentOfLimit)
	}
}
