package reactnative

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

type parentRegistrar interface {
	Register(invocationID string) (func(), error)
}

// execAsParent registers this process as the invocation's parent for the
// child's lifetime, so the xcelerate proxy can attribute builds whose
// launcher env it cannot read.
func (r *Runner) execAsParent(invocationID string, environ []string, name string, args []string) (int, error) {
	release := r.registerAsParent(invocationID)
	defer release()

	return r.execFn(environ, name, args...)
}

func (r *Runner) registerAsParent(invocationID string) func() {
	if r.parents == nil {
		return func() {}
	}

	unregister, err := r.parents.Register(invocationID)
	if err != nil {
		r.logger.Debugf("Parent invocation registration skipped: %v", err)

		return func() {}
	}

	stopWatching := unregisterOnSignal(unregister)

	return func() {
		stopWatching()
		unregister()
	}
}

// unregisterOnSignal runs unregister on a terminating signal, then re-raises it
// so the process still dies the way it would have without the hook.
func unregisterOnSignal(unregister func()) func() {
	sigs := make(chan os.Signal, 1)
	// Notify would un-ignore a signal inherited as SIG_IGN (nohup, background jobs).
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}

	done := make(chan struct{})

	go func() {
		select {
		case sig := <-sigs:
			unregister()
			signal.Stop(sigs)

			if s, ok := sig.(syscall.Signal); ok {
				_ = syscall.Kill(os.Getpid(), s)
			}
		case <-done:
		}
	}()

	var once sync.Once

	return func() {
		once.Do(func() {
			signal.Stop(sigs)
			close(done)
		})
	}
}
