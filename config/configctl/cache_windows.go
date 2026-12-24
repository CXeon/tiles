//go:build windows

package configctl

import "os"

// Windows 使用 NTFS ACL 而非 POSIX 权限位：Go 的 os.Chmod 仅影响只读位，
// os.Lstat 恒返回合成的 0666/0777 权限，且对目录调用 FlushFileBuffers 会返回
// Access is denied。因此 Windows 仅保留符号链接/文件类型检查与内容校验和验证，
// 跳过 POSIX 权限位校验与目录 fsync（生产部署建议使用 Linux）。
func ensureCacheDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

func restrictCacheFile(_ *os.File) error {
	return nil
}

func checkPlatformCacheMode(_, _ os.FileInfo) error {
	return nil
}

func syncDir(_ string) error {
	return nil
}
