// Package memlimit reads how much memory the server's container may use, and tells the Go runtime.
package memlimit

import (
	"os"
	"strconv"
	"strings"
)

// containerFile is where Linux (cgroup v2) states the limit, in bytes or "max".
const containerFile = "/sys/fs/cgroup/memory.max"

func limitAt(path string) (int64, bool) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a fixed path, a parameter only for the test
	if err != nil {
		return 0, false
	}
	limit, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || limit <= 0 {
		return 0, false
	}
	return limit, true
}

// Container is the memory limit of the server's container, when it has one.
func Container() (int64, bool) { return limitAt(containerFile) }

// Part is a budget of one part in parts of what the container has left once reserved is set aside for the
// rest of the process, never under floor or over most. Without a container limit it is most.
func Part(limit int64, limited bool, reserved, parts, floor, most int64) int64 {
	if !limited {
		return most
	}
	return min(max((limit-reserved)/parts, floor), most)
}
