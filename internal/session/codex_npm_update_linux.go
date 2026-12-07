package session

import "golang.org/x/sys/unix"

func swapCodexPackages(installed, staged string) error {
	return unix.Renameat2(unix.AT_FDCWD, installed, unix.AT_FDCWD, staged, unix.RENAME_EXCHANGE)
}
