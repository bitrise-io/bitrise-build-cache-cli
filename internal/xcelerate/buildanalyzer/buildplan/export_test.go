//go:build unit

package buildplan

import "time"

func LocateAt(derivedData string, now time.Time) (string, error) {
	return locate(derivedData, now)
}
