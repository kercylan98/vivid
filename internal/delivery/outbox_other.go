//go:build !windows && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package delivery

import "os"

func lockOutbox(*os.File) error          { return ErrOutboxUnsupported }
func replaceOutbox(string, string) error { return ErrOutboxUnsupported }
