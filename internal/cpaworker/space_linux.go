package cpaworker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// 此时完整下载已同步到同一文件系统。为事务日志、清单和回滚留出余量。
func preflightDisk(dir string) error {
	var fs unix.Statfs_t
	if unix.Statfs(dir, &fs) != nil || fs.Bsize <= 0 || fs.Bavail < (8<<20)/uint64(fs.Bsize) || fs.Flags&(unix.ST_NOEXEC|unix.ST_RDONLY) != 0 || unix.Access(dir, unix.X_OK|unix.W_OK) != nil {
		return errFile
	}
	return nil
}

// preflightSpace 在下载前检查剩余空间、挂载属性与目录写权限，避免先下完上百 MB 才发现无法落盘。
func preflightSpace(dir string, minFreeBytes uint64) error {
	var fs unix.Statfs_t
	if unix.Statfs(dir, &fs) != nil {
		return errors.New("无法读取安装目录所在文件系统信息")
	}
	if fs.Flags&unix.ST_RDONLY != 0 || fs.Flags&unix.ST_NOEXEC != 0 {
		return errors.New("安装目录所在文件系统为只读或禁止执行（noexec）")
	}
	if fs.Bsize <= 0 || fs.Bavail*uint64(fs.Bsize) < minFreeBytes {
		return errors.New("安装目录磁盘剩余空间不足以下载并保留回滚备份")
	}
	if unix.Access(dir, unix.X_OK|unix.W_OK) != nil {
		return errors.New("安装目录对当前运行用户不可写")
	}
	return nil
}
