package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/rs/zerolog/log"
)

// interruptContext returns a context that is cancelled by SIGINT/SIGTERM,
// plus a stop function the caller must defer.
//
// Why: the local flash path runs with a bare context.Background(), so an
// interrupted flash (Ctrl+C) died wherever it happened to be — possibly
// blocked inside the serial open, leaving the port wedged for every later
// opener (see wiki/espbrew-local-flash-hang.md). With an interrupt-aware
// context the operation aborts at its next cancellation check, deferred
// cleanups (flasher.Close) run, and the port is released.
//
// The first signal cancels the context; a second signal force-exits, so an
// operation stuck in an uninterruptible call (e.g. a wedged serial open that
// predates the open deadline) can still be killed.
func interruptContext() (context.Context, func()) {
	ch := signalChan()
	ctx, stop := newInterruptContext(ch)
	return ctx, func() {
		signal.Stop(ch)
		stop()
	}
}

// signalChan captures SIGINT/SIGTERM into a buffered channel.
func signalChan() chan os.Signal {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	return ch
}

// newInterruptContext is the testable core of interruptContext: it watches
// the supplied signal channel instead of installing a real handler. The
// returned stop function tears the watcher down WITHOUT cancelling the
// context — cancellation happens only on the first signal.
func newInterruptContext(signals <-chan os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		select {
		case sig, ok := <-signals:
			if !ok {
				return
			}
			log.Warn().Str("signal", sig.String()).
				Msg("Interrupt received — aborting the operation; send the signal again to force quit")
			cancel()
			// A second signal force-exits even if the operation ignores
			// cancellation.
			select {
			case sig2 := <-signals:
				log.Warn().Str("signal", sig2.String()).Msg("Forced quit")
				os.Exit(130)
			case <-done:
			}
		case <-done:
		}
	}()

	return ctx, func() {
		close(done)
	}
}
