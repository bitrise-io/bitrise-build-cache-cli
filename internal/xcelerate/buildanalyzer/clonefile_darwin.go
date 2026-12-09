//go:build darwin

package buildanalyzer

import "golang.org/x/sys/unix"

func cloneFile(src, dst string) error {
	return cloneErr(src, unix.Clonefile(src, dst, 0))
}
