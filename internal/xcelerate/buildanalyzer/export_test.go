//go:build unit

package buildanalyzer

import "time"

func LocateManifestAt(derivedData string, now time.Time) (string, error) {
	return locateManifest(derivedData, now)
}
