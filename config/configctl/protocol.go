package configctl

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/CXeon/tiles/config"
)

// 本文件实现 configctl v1 分发协议的运行时客户端侧子集（规范见
// https://github.com/CXeon/configctl/blob/main/docs/protocol-v1.md）：
//
//	/configctl/v1/{env}/{cluster}/{company}/{project}/active
//	/configctl/v1/{env}/{cluster}/{company}/{project}/releases/{release-id}/{service}/{color}/{namespace}
//
// 与 configctl 仓库保持零代码依赖，仅依靠版本化协议契约演进兼容。
const (
	// ProtocolVersion 是本客户端实现的 configctl 分发协议主版本。
	ProtocolVersion = "v1"
	// protocolRootPrefix 是 v1 协议在 etcd 中的固定根前缀。
	protocolRootPrefix = "/configctl/v1"

	defaultColor     = "clear"
	defaultNamespace = "application"

	activeSegment   = "active"
	releasesSegment = "releases"
)

var (
	errInvalidScope   = errors.New("invalid configuration scope")
	errInvalidRelease = errors.New("invalid configuration release")
	errInvalidPayload = errors.New("invalid configuration payload")

	// scopeSegmentPattern 要求首字符为字母或数字，同时排除 "." 与 ".."。
	scopeSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	releaseIDPattern    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

func validateScopeSegment(kind, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s is empty", errInvalidScope, kind)
	}
	if !scopeSegmentPattern.MatchString(value) {
		return fmt.Errorf("%w: %s %q has illegal characters", errInvalidScope, kind, value)
	}
	return nil
}

// normalizeScope 补齐 Color/Namespace 默认值并校验全部七个作用域维度。
func normalizeScope(scope config.Scope) (config.Scope, error) {
	if scope.Color == "" {
		scope.Color = defaultColor
	}
	if scope.Namespace == "" {
		scope.Namespace = defaultNamespace
	}
	for _, segment := range []struct{ kind, value string }{
		{"env", scope.Env},
		{"cluster", scope.Cluster},
		{"company", scope.Company},
		{"project", scope.Project},
		{"service", scope.Service},
		{"color", scope.Color},
		{"namespace", scope.Namespace},
	} {
		if err := validateScopeSegment(segment.kind, segment.value); err != nil {
			return config.Scope{}, err
		}
	}
	return scope, nil
}

func validateProjectScope(scope config.Scope) error {
	for _, segment := range []struct{ kind, value string }{
		{"env", scope.Env},
		{"cluster", scope.Cluster},
		{"company", scope.Company},
		{"project", scope.Project},
	} {
		if err := validateScopeSegment(segment.kind, segment.value); err != nil {
			return err
		}
	}
	return nil
}

func validateReleaseID(releaseID string) error {
	if !releaseIDPattern.MatchString(releaseID) {
		return fmt.Errorf("%w: release id is not a lowercase git object id", errInvalidRelease)
	}
	return nil
}

func joinProtocolKey(segments ...string) string {
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		escaped[i] = url.PathEscape(segment)
	}
	return protocolRootPrefix + "/" + strings.Join(escaped, "/")
}

// activeKey 构造项目级 active 指针键。
func activeKey(scope config.Scope) (string, error) {
	if err := validateProjectScope(scope); err != nil {
		return "", err
	}
	return joinProtocolKey(scope.Env, scope.Cluster, scope.Company, scope.Project, activeSegment), nil
}

// configKey 构造指定 release 下某个服务/颜色/namespace 的有效配置键。
func configKey(scope config.Scope, releaseID string) (string, error) {
	normalized, err := normalizeScope(scope)
	if err != nil {
		return "", err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return "", err
	}
	return joinProtocolKey(
		normalized.Env,
		normalized.Cluster,
		normalized.Company,
		normalized.Project,
		releasesSegment,
		releaseID,
		normalized.Service,
		normalized.Color,
		normalized.Namespace,
	), nil
}

// decodeObject 解码单个 JSON 对象配置载荷，拒绝非对象根节点与尾随数据。
// 使用 UseNumber 保留大整数精确度，避免 >2^53 的 64 位整数在 float64 中
// 丢失精度以及 7 位以上整数在 GetString 中被格式化为科学计数法。
func decodeObject(payload []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil || value == nil {
		return nil, fmt.Errorf("%w: payload is not a JSON object", errInvalidPayload)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%w: payload has trailing data", errInvalidPayload)
	}
	restoreJSONNumbers(value)
	return value, nil
}

func restoreJSONNumbers(value map[string]any) {
	for key, child := range value {
		value[key] = restoreJSONNumber(child)
	}
}

func restoreJSONNumber(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		restoreJSONNumbers(typed)
		return typed
	case []any:
		for index, child := range typed {
			typed[index] = restoreJSONNumber(child)
		}
		return typed
	case json.Number:
		if integer, err := typed.Int64(); err == nil {
			return integer
		}
		if unsigned, err := strconv.ParseUint(typed.String(), 10, 64); err == nil {
			return unsigned
		}
		if floatVal, err := typed.Float64(); err == nil {
			return floatVal
		}
		return typed.String()
	default:
		return value
	}
}

// checksum 返回 payload 的小写十六进制 SHA-256。
func checksum(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}
