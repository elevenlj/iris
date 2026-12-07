//go:build !darwin && !linux

package session

import "errors"

func swapCodexPackages(_, _ string) error {
	return errors.New("atomic Codex package replacement is unavailable")
}
