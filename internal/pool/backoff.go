package pool

import (
	"math/rand/v2"
	"time"
)

const (
	// maxDelay caps the wait between attempts.
	maxDelay = 60 * time.Second
	// resetAfter is how long a failed attempt must have lasted to count as a
	// brief outage rather than a fast failure: the counter drops back to 1.
	resetAfter = 120 * time.Second
)

// baseDelay is min(60, 2^min(n,6)) seconds, before jitter.
func baseDelay(n int) time.Duration {
	return min(time.Second<<min(n, 6), maxDelay)
}

// backoff is one Slot's failure counter. It counts failures since the last
// success, and is used only from that Slot's goroutine.
type backoff struct{ n int }

// failure records a failed attempt that lasted lasted. It returns how long to
// wait (the base delay plus up to 1 s of jitter) and whether this is the first
// failure of a streak, the only one that prints the host.log tail.
//
// A long attempt resets the counter to 1, not 0: a permanent error that takes
// more than resetAfter each time is still one streak, so its tail prints once.
func (b *backoff) failure(lasted time.Duration) (delay time.Duration, first bool) {
	first = b.n == 0
	if lasted >= resetAfter {
		b.n = 1
	} else {
		b.n = min(b.n+1, 6)
	}
	return baseDelay(b.n) + rand.N(time.Second), first
}

// success ends the streak.
func (b *backoff) success() { b.n = 0 }
