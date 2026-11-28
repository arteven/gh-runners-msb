package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// escalate runs steps[i] on the i-th signal, until done closes. Signals after
// the last step are ignored.
func escalate(sigs <-chan os.Signal, done <-chan struct{}, steps ...func()) {
	for _, step := range steps {
		select {
		case <-sigs:
			step()
		case <-done:
			return
		}
	}
}

// onSignals runs steps[i] on the i-th SIGINT or SIGTERM: SIGTERM behaves
// exactly like Ctrl-C, so a supervisor's stop timeout bounds a Drain. stop
// ends the escalation and restores the default signal behaviour.
func onSignals(steps ...func()) (stop func()) {
	sigs := make(chan os.Signal, len(steps))
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		escalate(sigs, done, steps...)
	}()
	return func() {
		signal.Stop(sigs)
		close(done)
		<-finished
	}
}
