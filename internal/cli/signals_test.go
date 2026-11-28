package cli

import (
	"os"
	"syscall"
	"testing"
	"time"
)

func runEscalate(sigs chan os.Signal, done chan struct{}, steps ...func()) <-chan struct{} {
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		escalate(sigs, done, steps...)
	}()
	return finished
}

func TestEscalateRunsStepsInOrderAndIgnoresLaterSignals(t *testing.T) {
	sigs := make(chan os.Signal, 4)
	done := make(chan struct{})
	calls := make(chan int, 4)
	finished := runEscalate(sigs, done,
		func() { calls <- 1 }, func() { calls <- 2 }, func() { calls <- 3 })

	sigs <- syscall.SIGINT
	sigs <- syscall.SIGTERM // SIGTERM counts like Ctrl-C
	sigs <- syscall.SIGINT
	sigs <- syscall.SIGINT // a 4th is ignored
	<-finished
	close(calls)
	var got []int
	for c := range calls {
		got = append(got, c)
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Errorf("steps ran as %v, want [1 2 3]", got)
	}
}

func TestEscalateStopsWhenDoneCloses(t *testing.T) {
	sigs := make(chan os.Signal, 2)
	done := make(chan struct{})
	ran := 0
	finished := runEscalate(sigs, done, func() { ran++ }, func() { ran++ })
	close(done)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("escalate did not return after done closed")
	}
	sigs <- syscall.SIGINT
	if ran != 0 {
		t.Errorf("%d steps ran after done", ran)
	}
}
