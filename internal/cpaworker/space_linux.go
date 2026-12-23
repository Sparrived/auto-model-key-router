package cpaworker

import "golang.org/x/sys/unix"

// 此时完整下载已同步到同一文件系统。为事务日志、清单和回滚留出余量。
func preflightDisk(dir string) error {
	var fs unix.Statfs_t
	if unix.Statfs(dir, &fs) != nil || fs.Bsize <= 0 || fs.Bavail < (8<<20)/uint64(fs.Bsize) || fs.Flags&(unix.ST_NOEXEC|unix.ST_RDONLY) != 0 || unix.Access(dir, unix.X_OK|unix.W_OK) != nil {
		return errFile
	}
	return nil
}
