package viper

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strings"

	"github.com/joho/godotenv"
)

// envResolver 按优先级（进程环境变量 > .env 文件）解析逻辑配置路径对应的环境变量覆盖值。
type envResolver struct {
	prefix         string
	disableAutoEnv bool
	envFile        map[string]string
	lookupEnv      func(string) (string, bool)
}

// loadEnvFile 从指定路径读取 .env 文件并返回键值映射，不修改全局进程环境变量。
// 当 path 为空字符串时直接返回 (nil, nil)，不尝试读取当前工作目录下的默认 .env。
// 错误信息仅包含文件路径与错误类别，绝不回显 .env 文件内容。
func loadEnvFile(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("viper config: open env file %q: %w", path, err)
	}
	defer f.Close()

	data, err := godotenv.Parse(f)
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return nil, fmt.Errorf("viper config: read env file %q: %w", path, pathErr)
		}
		return nil, fmt.Errorf("viper config: parse env file %q: invalid syntax", path)
	}
	return data, nil
}

// newEnvResolver 创建隔离的环境变量解析器，深拷贝 envFileData 以防外部修改。
func newEnvResolver(prefix string, disableAutoEnv bool, envFileData map[string]string) *envResolver {
	var copied map[string]string
	if len(envFileData) > 0 {
		copied = maps.Clone(envFileData)
	}
	return &envResolver{
		prefix:         prefix,
		disableAutoEnv: disableAutoEnv,
		envFile:        copied,
		lookupEnv:      os.LookupEnv,
	}
}

// envKey 将逻辑路径映射为环境变量名（"." 转 "_" 并全大写，必要时添加大写前缀）。
func envKey(prefix, logicalPath string) string {
	normalized := strings.ToUpper(strings.ReplaceAll(logicalPath, ".", "_"))
	if prefix == "" {
		return normalized
	}
	return strings.ToUpper(prefix) + "_" + normalized
}

// lookup 查询逻辑路径对应的环境变量覆盖值，优先级为：进程环境变量（未禁用时）> .env 文件。
// 若 r 为 nil 或 logicalPath 为空，安全返回 ("", false)。
func (r *envResolver) lookup(logicalPath string) (string, bool) {
	if r == nil || logicalPath == "" {
		return "", false
	}

	key := envKey(r.prefix, logicalPath)

	if !r.disableAutoEnv {
		lookupFn := r.lookupEnv
		if lookupFn == nil {
			lookupFn = os.LookupEnv
		}
		if val, ok := lookupFn(key); ok {
			return val, true
		}
	}

	if val, ok := r.envFile[key]; ok {
		return val, true
	}

	return "", false
}
