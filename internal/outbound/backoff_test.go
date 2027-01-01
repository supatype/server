package outbound

import (
	"testing"
	"time"
)

func TestBackoffFollowsTheScheduleAndALongerRetryAfter(t *testing.T) {
	same := func(d time.Duration) time.Duration { return d }
	for _, c := range []struct {
		attempt    int
		retryAfter time.Duration
		want       time.Duration
	}{
		{-1, 0, 30 * time.Second}, {1, 0, 30 * time.Second}, {2, 0, 2 * time.Minute}, {3, 0, 10 * time.Minute},
		{4, 0, time.Hour}, {99, 0, time.Hour}, {1, 5 * time.Second, 30 * time.Second}, {1, time.Minute, time.Minute},
		{1, MaxRetryAfter + time.Minute, MaxRetryAfter},
	} {
		if got := Backoff(c.attempt, c.retryAfter, same); got != c.want {
			t.Errorf("Backoff(%d, %s) = %s, want %s", c.attempt, c.retryAfter, got, c.want)
		}
	}
	for range 100 {
		if got := Jittered(10 * time.Second); got < 8*time.Second || got > 12*time.Second {
			t.Fatalf("Jittered(10s) = %s, want within 20 percent", got)
		}
	}
}
