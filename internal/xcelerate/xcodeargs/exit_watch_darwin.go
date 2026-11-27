//go:build darwin

package xcodeargs

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// watchExit sends when pid exits, without reaping it; the channel closes unsent when pid can't be watched.
func watchExit(pid int) <-chan time.Time {
	exited := make(chan time.Time, 1)

	kq, err := unix.Kqueue()
	if err != nil {
		close(exited)

		return exited
	}

	exit := unix.Kevent_t{
		Ident:  uint64(pid), //nolint:gosec // a started process's pid is positive
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{exit}, nil, nil); err != nil {
		_ = unix.Close(kq)
		close(exited)

		return exited
	}

	go func() {
		defer close(exited)
		defer unix.Close(kq)

		events := make([]unix.Kevent_t, 1)
		for {
			n, err := unix.Kevent(kq, nil, events, nil)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err == nil && n > 0 {
				exited <- time.Now()
			}

			return
		}
	}()

	return exited
}
