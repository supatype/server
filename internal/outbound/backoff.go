package outbound

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

// MaxAttempts is how many attempts one automatic delivery cycle makes, for a caller on Backoff.
const MaxAttempts = 5

// retryWaits are the delays between the five attempts: after attempt 1, 2, 3 and 4.
var retryWaits = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}

// Backoff is how long to wait after the given attempt of a cycle, counted from 1. A Retry-After
// longer than the schedule's own wait is followed, up to MaxRetryAfter.
func Backoff(attempt int, retryAfter time.Duration, jitter func(time.Duration) time.Duration) time.Duration {
	wait := jitter(retryWaits[min(max(attempt, 1), len(retryWaits))-1])
	return max(wait, min(retryAfter, MaxRetryAfter))
}

// Jittered spreads d by plus or minus 20 percent, so that deliveries that failed together are not
// all tried again together.
func Jittered(d time.Duration) time.Duration {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return d
	}
	unit := float64(binary.LittleEndian.Uint64(b[:])>>11) / float64(uint64(1)<<53)
	return time.Duration(float64(d) * (0.8 + 0.4*unit))
}
