package pool

import (
	"testing"
	"time"
)

func TestBaseDelaySequenceAndCap(t *testing.T) {
	for n, want := range map[int]time.Duration{
		1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second, 4: 16 * time.Second,
		5: 32 * time.Second, 6: 60 * time.Second, 7: 60 * time.Second,
		1000: 60 * time.Second, 1 << 62: 60 * time.Second,
	} {
		if got := baseDelay(n); got != want {
			t.Errorf("baseDelay(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestQuickFailuresBackOffWithBoundedJitter(t *testing.T) {
	var b backoff
	for i, base := range []time.Duration{2, 4, 8, 16, 32, 60, 60, 60} {
		base *= time.Second
		for range 200 { // jitter is random: sample the bound
			probe := b
			d, first := probe.failure(time.Second)
			if d < base || d >= base+time.Second {
				t.Fatalf("failure %d: delay %s, want [%s, %s)", i+1, d, base, base+time.Second)
			}
			if first != (i == 0) {
				t.Fatalf("failure %d: first = %v", i+1, first)
			}
		}
		b.failure(time.Second)
	}
}

func TestLongFailureResetsToOneButDoesNotStartANewStreak(t *testing.T) {
	var b backoff
	for range 5 {
		b.failure(time.Second)
	}
	d, first := b.failure(resetAfter)
	if first {
		t.Error("a 120 s failure after a streak must not be first")
	}
	if d < 2*time.Second || d >= 3*time.Second {
		t.Errorf("delay after reset = %s, want 2 s + jitter", d)
	}
	d, first = b.failure(time.Second)
	if first || d < 4*time.Second || d >= 5*time.Second {
		t.Errorf("next failure = %s first=%v, want 4 s, not first", d, first)
	}
}

func TestShortOfResetThresholdKeepsBackingOff(t *testing.T) {
	var b backoff
	b.failure(time.Second)
	if d, _ := b.failure(resetAfter - time.Nanosecond); d < 4*time.Second {
		t.Errorf("delay = %s, want 4 s+", d)
	}
}

func TestSuccessEndsTheStreak(t *testing.T) {
	var b backoff
	for range 4 {
		b.failure(time.Second)
	}
	b.success()
	d, first := b.failure(time.Second)
	if !first || d < 2*time.Second || d >= 3*time.Second {
		t.Errorf("after success: %s first=%v, want 2 s, first", d, first)
	}
}
