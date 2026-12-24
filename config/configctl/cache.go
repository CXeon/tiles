package configctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrInvalidCache 报告本地缓存文件违反缓存协议（schema 版本、release ID、
// 校验和、载荷结构、符号链接或文件权限）。错误文本只描述原因类别，不携带
// 任何配置值。
var ErrInvalidCache = errors.New("invalid configuration cache")

// cacheSchemaVersion 是 save 写入且 load 唯一接受的缓存封装 schema 版本。
const cacheSchemaVersion = 1

// cacheEnvelope 是本地缓存的带版本封装：载荷原文（data）连同其校验和与
// 所属 release 一起持久化，load 据此验证缓存的完整性。
type cacheEnvelope struct {
	SchemaVersion int             `json:"schemaVersion"`
	ReleaseID     string          `json:"releaseId"`
	SHA256        string          `json:"sha256"`
	SavedAt       time.Time       `json:"savedAt"`
	Data          json.RawMessage `json:"data"`
}

// diskCache 把最近一次已知正确的快照持久化为一个私有文件。
type diskCache struct {
	path string
}

// newDiskCache 返回作用于 path 的本地快照缓存。
func newDiskCache(path string) *diskCache {
	return &diskCache{path: path}
}

// save 原子地持久化快照 s：确保直接父目录存在（Unix 下为 0700），在同目录
// 写入临时文件（Unix 下收紧为 0600），Sync 并关闭后重命名为目标文件，最后
// 在 Unix 下同步父目录。任何失败只删除本次创建的那个临时文件，绝不触碰
// 既有目标文件，读者因此只会看到完整写入的缓存。
func (c *diskCache) save(s *snapshot) error {
	dir := filepath.Dir(c.path)
	if err := ensureCacheDir(dir); err != nil {
		return err
	}
	// canonical 与落盘后 data 字段的字节完全一致（编码/解码往返不变），
	// 校验和按它计算，载荷含空白或 HTML 字符时依然能通过验证。
	canonical, err := json.Marshal(json.RawMessage(s.payload))
	if err != nil {
		return errors.New("persist snapshot: payload is not valid JSON")
	}
	encoded, err := json.Marshal(cacheEnvelope{
		SchemaVersion: cacheSchemaVersion,
		ReleaseID:     s.releaseID,
		SHA256:        checksum(canonical),
		SavedAt:       time.Now(),
		Data:          canonical,
	})
	if err != nil {
		return fmt.Errorf("persist snapshot: encode envelope: %w", err)
	}

	temp, err := os.CreateTemp(dir, filepath.Base(c.path)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	if err := restrictCacheFile(temp); err != nil {
		temp.Close()
		os.Remove(tempPath)
		return err
	}
	if _, err := temp.Write(encoded); err != nil {
		temp.Close()
		os.Remove(tempPath)
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		os.Remove(tempPath)
		return err
	}
	if err := temp.Close(); err != nil {
		os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, c.path); err != nil {
		os.Remove(tempPath)
		return err
	}
	return syncDir(dir)
}

// load 读取并校验缓存的快照。schema 版本错误、release ID 为空或格式
// 无效、校验和不匹配、JSON 根节点不是有效对象、存在符号链接或（Unix 下）
// 文件权限宽于 0600 / 直接父目录权限宽于 0700，均返回 ErrInvalidCache；
// 文件不存在等 IO 错误原样返回。从缓存加载的快照总是标记为过期
// （stale=true），loadedAt 取封装中的 SavedAt 以保留快照的持久化时间。
func (c *diskCache) load() (*snapshot, error) {
	if err := checkCachePermissions(c.path); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return nil, err
	}
	var envelope cacheEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("%w: envelope is not valid JSON", ErrInvalidCache)
	}
	if envelope.SchemaVersion != cacheSchemaVersion {
		return nil, fmt.Errorf("%w: unsupported schema version %d", ErrInvalidCache, envelope.SchemaVersion)
	}
	if err := validateReleaseID(envelope.ReleaseID); err != nil {
		return nil, fmt.Errorf("%w: release id is missing or malformed", ErrInvalidCache)
	}
	if envelope.SHA256 != checksum(envelope.Data) {
		return nil, fmt.Errorf("%w: checksum mismatch", ErrInvalidCache)
	}
	snap, err := newSnapshot(envelope.ReleaseID, envelope.Data, true, envelope.SavedAt)
	if err != nil {
		return nil, fmt.Errorf("%w: data is not a JSON object", ErrInvalidCache)
	}
	return snap, nil
}

// checkCachePermissions 拒绝符号链接、非普通文件以及非真实目录；在 Unix
// 平台上进一步拒绝宽于 0600 的缓存文件或宽于 0700 的直接父目录。
func checkCachePermissions(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: cache path must be a regular file", ErrInvalidCache)
	}
	dirInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return fmt.Errorf("%w: cache parent must be a real directory", ErrInvalidCache)
	}
	return checkPlatformCacheMode(info, dirInfo)
}
