package etcd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/CXeon/tiles/internal/configdist"
)

// ErrInvalidCache 报告本地缓存文件违反缓存协议（schema 版本、release ID、
// 校验和、载荷结构或文件权限）。错误文本只描述原因类别，不携带任何配置值。
var ErrInvalidCache = errors.New("invalid configuration cache")

// cacheSchemaVersion 是 save 写入且 load 唯一接受的缓存封装 schema 版本。
const cacheSchemaVersion = 1

// cacheReleaseIDPattern 与 internal/configdist 的 release ID 规则一致
// （小写 git object id）。该规则在 configdist 中未导出，且缓存校验不应
// 依赖 keyspace API，故在此镜像一份；两处必须同步修改。
var cacheReleaseIDPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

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

// save 原子地持久化快照 s：确保直接父目录为 0700，在同目录写入 0600 的
// 临时文件，Sync 并关闭后重命名为目标文件，把目标权限设为 0600，最后
// 同步父目录。任何失败只删除本次创建的那个临时文件，绝不触碰既有目标
// 文件，读者因此只会看到完整写入的缓存。
func (c *diskCache) save(s *snapshot) error {
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll 的 perm 会被 umask 收紧，也不会收紧已存在目录，因此显式
	// Chmod 保证直接父目录始终为 0700。
	if err := os.Chmod(dir, 0o700); err != nil {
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
		SHA256:        configdist.Checksum(canonical),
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
	if err := os.Chmod(c.path, 0o600); err != nil {
		return err
	}
	return syncDir(dir)
}

// load 读取并校验缓存的快照。schema 版本错误、release ID 为空或格式
// 无效、校验和不匹配、JSON 根节点不是有效对象、缓存文件权限宽于 0600
// 或直接父目录权限宽于 0700，均返回 ErrInvalidCache；文件不存在等 IO
// 错误原样返回，由调用方决定是否执行完整加载。从缓存加载的快照总是
// 标记为过期（stale=true），loadedAt 取封装中的 SavedAt 以保留快照的
// 持久化时间。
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
	if !cacheReleaseIDPattern.MatchString(envelope.ReleaseID) {
		return nil, fmt.Errorf("%w: release id is missing or malformed", ErrInvalidCache)
	}
	if envelope.SHA256 != configdist.Checksum(envelope.Data) {
		return nil, fmt.Errorf("%w: checksum mismatch", ErrInvalidCache)
	}
	snap, err := newSnapshot(envelope.ReleaseID, envelope.Data, true, envelope.SavedAt)
	if err != nil {
		return nil, fmt.Errorf("%w: data is not a JSON object", ErrInvalidCache)
	}
	return snap, nil
}

// checkCachePermissions 拒绝权限宽于 0600 的缓存文件或宽于 0700 的直接
// 父目录：本地缓存是明文，一旦组用户或其他用户可读即视为不可信。
func checkCachePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&^0o600 != 0 {
		return fmt.Errorf("%w: file permissions are wider than 0600", ErrInvalidCache)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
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
