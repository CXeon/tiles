//go:build !windows

package configctl

import (
	"fmt"
	"os"
)

func ensureCacheDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll 的 perm 会被 umask 收紧，也不会收紧已存在目录，因此显式
	// Chmod 保证直接父目录始终为 0700。
	return os.Chmod(dir, 0o700)
}

func restrictCacheFile(f *os.File) error {
	return f.Chmod(0o600)
}

func checkPlatformCacheMode(fileInfo, dirInfo os.FileInfo) error {
	if fileInfo.Mode().Perm()&^0o600 != 0 {
		return fmt.Errorf("%w: file permissions are wider than 0600", ErrInvalidCache)
	}
	if dirInfo.Mode().Perm()&^0o700 != 0 {
		return fmt.Errorf("%w: directory permissions are wider than 0700", ErrInvalidCache)
	}
	return nil
}

// syncDir 把目录元数据（rename 的结果）刷到磁盘。
func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}
