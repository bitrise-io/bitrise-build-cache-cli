//go:build !darwin

package priorcopy

import "fmt"

// cloneFile is unsupported off darwin, where no Xcode build runs.
func cloneFile(src, _ string) error {
	return fmt.Errorf("%w: %s", errCloneUnsupported, src)
}
