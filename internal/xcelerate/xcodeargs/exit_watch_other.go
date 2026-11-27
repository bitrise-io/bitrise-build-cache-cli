//go:build !darwin

package xcodeargs

import "time"

func watchExit(int) <-chan time.Time {
	exited := make(chan time.Time)
	close(exited)

	return exited
}
