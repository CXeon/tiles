package etcd

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/CXeon/tiles/internal/configdist"
	"github.com/mitchellh/mapstructure"
)

// snapshot 是一个 release 配置载荷解码后的不可变快照。所有读取方法在
// 返回容器值前克隆数据，调用方永远无法修改快照内部状态。
type snapshot struct {
	releaseID string
	checksum  string
	data      map[string]any
	payload   []byte
	stale     bool
	loadedAt  time.Time
}

// newSnapshot 解码 payload 并构造不可变快照。payload 字节会被复制，
// 调用方随后修改原切片不会使存储的校验和失效。payload 不是单个 JSON
// 对象时返回 configdist.ErrInvalidPayload。
func newSnapshot(releaseID string, payload []byte, stale bool, loadedAt time.Time) (*snapshot, error) {
	data, err := configdist.DecodeObject(payload)
	if err != nil {
		return nil, err
	}
	owned := make([]byte, len(payload))
	copy(owned, payload)
	return &snapshot{
		releaseID: releaseID,
		checksum:  configdist.Checksum(owned),
		data:      data,
		payload:   owned,
		stale:     stale,
		loadedAt:  loadedAt,
	}, nil
}

// get 返回点号分隔路径处的值；路径不存在或中间层级不是对象时返回 nil。
// 容器值（map/slice）返回深拷贝。
func (s *snapshot) get(key string) any {
	value, ok := s.lookup(key)
	if !ok {
		return nil
	}
	return cloneValue(value)
}

// lookup 按点号分隔路径逐级查找，返回未克隆的内部值；找不到返回 ok=false。
func (s *snapshot) lookup(key string) (any, bool) {
	var current any = s.data
	for _, segment := range strings.Split(key, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := object[segment]
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}

func (s *snapshot) getString(key string) string {
	return toString(s.get(key))
}

func (s *snapshot) getInt(key string) int {
	return toInt(s.get(key))
}

func (s *snapshot) getBool(key string) bool {
	return toBool(s.get(key))
}

func (s *snapshot) getFloat64(key string) float64 {
	return toFloat64(s.get(key))
}

// unmarshal 将整个快照反序列化到 target（需 mapstructure tag）。
// mapstructure 的错误可能携带配置值，因此失败时统一转换为只含目标
// 类型的 ErrDecodeConfig，不包装原始错误。
func (s *snapshot) unmarshal(target any) error {
	if err := mapstructure.Decode(cloneValue(s.data), target); err != nil {
		return fmt.Errorf("%w: decode root into %T", ErrDecodeConfig, target)
	}
	return nil
}

// unmarshalKey 将指定 key 下的子配置反序列化到 target；key 不存在时
// 返回 config.ErrKeyNotFound。错误处理与 unmarshal 相同，不泄漏配置值。
func (s *snapshot) unmarshalKey(key string, target any) error {
	value, ok := s.lookup(key)
	if !ok || value == nil {
		return config.ErrKeyNotFound
	}
	if err := mapstructure.Decode(cloneValue(value), target); err != nil {
		return fmt.Errorf("%w: decode key %q into %T", ErrDecodeConfig, key, target)
	}
	return nil
}

// diffSnapshots 逐叶子比较两个快照，返回按键排序的变更事件。只有对象
// 容器会展开，slice 和标量视为叶子；叶子值用 reflect.DeepEqual 比较。
// 传入 nil 快照按空配置处理。
func diffSnapshots(oldSnapshot, newSnapshot *snapshot) *config.ChangeEvent {
	oldLeaves := make(map[string]any)
	if oldSnapshot != nil {
		collectLeaves("", oldSnapshot.data, oldLeaves)
	}
	newLeaves := make(map[string]any)
	if newSnapshot != nil {
		collectLeaves("", newSnapshot.data, newLeaves)
	}

	keys := make([]string, 0, len(oldLeaves)+len(newLeaves))
	for key := range oldLeaves {
		keys = append(keys, key)
	}
	for key := range newLeaves {
		if _, ok := oldLeaves[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)

	changes := make([]config.Change, 0, len(keys))
	for _, key := range keys {
		oldValue, inOld := oldLeaves[key]
		newValue, inNew := newLeaves[key]
		switch {
		case !inOld:
			changes = append(changes, config.Change{
				Key:        key,
				OldValue:   nil,
				NewValue:   cloneValue(newValue),
				ChangeType: config.ChangeTypeAdded,
			})
		case !inNew:
			changes = append(changes, config.Change{
				Key:        key,
				OldValue:   cloneValue(oldValue),
				NewValue:   nil,
				ChangeType: config.ChangeTypeDeleted,
			})
		case !reflect.DeepEqual(oldValue, newValue):
			changes = append(changes, config.Change{
				Key:        key,
				OldValue:   cloneValue(oldValue),
				NewValue:   cloneValue(newValue),
				ChangeType: config.ChangeTypeModified,
			})
		}
	}
	return &config.ChangeEvent{Changes: changes}
}

// collectLeaves 展开嵌套对象，把每个叶子值记录为 "a.b.c" 形式的路径。
func collectLeaves(prefix string, data map[string]any, leaves map[string]any) {
	for key, value := range data {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if nested, ok := value.(map[string]any); ok {
			collectLeaves(path, nested, leaves)
			continue
		}
		leaves[path] = value
	}
}

// cloneValue 返回容器值的深拷贝；标量原样返回。
func cloneValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(typed))
		for key, nested := range typed {
			cloned[key] = cloneValue(nested)
		}
		return cloned
	case []any:
		cloned := make([]any, len(typed))
		for index, item := range typed {
			cloned[index] = cloneValue(item)
		}
		return cloned
	default:
		return typed
	}
}

// toString 与 Apollo/Viper 的 GetString 语义一致：字符串原样返回，其他
// 标量按默认格式化，缺失值返回空字符串。
func toString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// toInt 转换各类数值类型（浮点截断，与 Apollo/Viper 一致）；数字字符串
// 按 Viper/cast 语义解析（strconv.ParseInt 基数 0）；其余返回 0。
func toInt(value any) int {
	switch typed := value.(type) {
	case int:
		return typed
	case int32:
		return int(typed)
	case int64:
		return int(typed)
	case float32:
		return int(typed)
	case float64:
		return int(typed)
	case string:
		if parsed, err := strconv.ParseInt(typed, 0, strconv.IntSize); err == nil {
			return int(parsed)
		}
		return 0
	default:
		return 0
	}
}

// toBool 接受布尔值，以及 Viper（strconv.ParseBool）和 Apollo（"yes"）
// 认可的全部字符串拼法；其余返回 false。
func toBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		if parsed, err := strconv.ParseBool(typed); err == nil {
			return parsed
		}
		return typed == "yes"
	default:
		return false
	}
}

// toFloat64 转换各类数值类型；数字字符串按 Viper/cast 语义解析；其余
// 返回 0。
func toFloat64(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int32:
		return float64(typed)
	case int64:
		return float64(typed)
	case string:
		if parsed, err := strconv.ParseFloat(typed, 64); err == nil {
			return parsed
		}
		return 0
	default:
		return 0
	}
}
