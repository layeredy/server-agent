//go:build !windows

package main

import (
	"os"
	"syscall"
)

func prepareUpdate(file *os.File, info os.FileInfo) error {
	stat := info.Sys().(*syscall.Stat_t)
	staged, err := file.Stat()
	if err != nil {
		return err
	}
	owner := staged.Sys().(*syscall.Stat_t)
	if owner.Uid != stat.Uid || owner.Gid != stat.Gid {
		if err := file.Chown(int(stat.Uid), int(stat.Gid)); err != nil {
			return err
		}
	}
	return file.Chmod(info.Mode().Perm())
}

func replaceAgent(staged, executable string) error {
	return os.Rename(staged, executable)
}
