//go:build !windows && !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package autoupdate

import "os"

func lock(*os.File) error  { return os.ErrInvalid }
func syncDir(string) error { return nil }
