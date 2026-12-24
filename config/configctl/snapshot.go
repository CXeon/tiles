package configctl

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/go-viper/mapstructure/v2"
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
// 对象时返回 errInvalidPayload。
func newSnapshot(releaseID string, payload []byte, stale bool, loadedAt time.Time) (*snapshot, error) {
	data, err := decodeObject(payload)
	if err != nil {
		return nil, err
	}
	owned := make([]byte, len(payload))
	copy(owned, payload)
	return &snapshot{
		releaseID: releaseID,
		checksum:  checksum(owned),
		data:      data,
		payload:   owned,
		stale:     stale,
		loadedAt:  loadedAt,
	}, nil
}

// lookup 按点号分隔路径逐级查找，返回未克隆的内部值；空路径、含空段或
// 找不到均返回 ok=false。
func (s *snapshot) lookup(key string) (any, bool) {
	if s == nil || s.data == nil || key == "" {
		return nil, false
	}
	var current any = s.data
	for _, segment := range strings.Split(key, ".") {
		if segment == "" {
			return nil, false
		}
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

func (s *snapshot) has(key string) bool {
	_, ok := s.lookup(key)
	return ok
}

// get 返回点号分隔路径处的值；路径不存在时返回 config.ErrKeyNotFound。
// 容器值（map/slice）返回深拷贝。
func (s *snapshot) get(key string) (any, error) {
	value, ok := s.lookup(key)
	if !ok {
		return nil, config.ErrKeyNotFound
	}
	return cloneValue(value), nil
}

func (s *snapshot) getString(key string) (string, error) {
	value, err := s.get(key)
	if err != nil {
		return "", err
	}
	return toString(key, value)
}

func (s *snapshot) getInt(key string) (int, error) {
	value, err := s.get(key)
	if err != nil {
		return 0, err
	}
	return toInt(key, value)
}

func (s *snapshot) getBool(key string) (bool, error) {
	value, err := s.get(key)
	if err != nil {
		return false, err
	}
	return toBool(key, value)
}

func (s *snapshot) getFloat64(key string) (float64, error) {
	value, err := s.get(key)
	if err != nil {
		return 0, err
	}
	return toFloat64(key, value)
}

func decodeInto(input, target any) error {
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		TagName:          "mapstructure",
		Squash:           false,
		WeaklyTypedInput: true,
		Result:           target,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToWeakSliceHookFunc(","),
		),
	})
	if err != nil {
		return err
	}
	return dec.Decode(input)
}

// unmarshal 将整个快照反序列化到 target（需 mapstructure tag）。
// mapstructure 的错误可能携带配置值，因此失败时统一转换为只含目标
// 类型的 ErrDecodeConfig，不包装原始错误。
func (s *snapshot) unmarshal(target any) error {
	if err := decodeInto(cloneValue(s.data), target); err != nil {
		return fmt.Errorf("%w: decode root into %T", ErrDecodeConfig, target)
	}
	return nil
}

// unmarshalKey 将指定 key 下的子配置反序列化到 target；key 不存在或值为
// null 时返回 config.ErrKeyNotFound。错误处理与 unmarshal 相同，不泄漏配置值。
func (s *snapshot) unmarshalKey(key string, target any) error {
	value, ok := s.lookup(key)
	if !ok || value == nil {
		return config.ErrKeyNotFound
	}
	if err := decodeInto(cloneValue(value), target); err != nil {
		return fmt.Errorf("%w: decode key %q into %T", ErrDecodeConfig, key, target)
	}
	return nil
}

// diffSnapshots 逐叶子比较两个快照，返回按键排序的脱敏变更事件（仅含 Key
// 与 ChangeType，不含配置值）。只有对象容器会展开，slice 和标量视为叶子；
// 叶子值用 reflect.DeepEqual 比较。传入 nil 快照按空配置处理。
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
				ChangeType: config.ChangeTypeAdded,
			})
		case !inNew:
			changes = append(changes, config.Change{
				Key:        key,
				ChangeType: config.ChangeTypeDeleted,
			})
		case !reflect.DeepEqual(oldValue, newValue):
			changes = append(changes, config.Change{
				Key:        key,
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

func typeMismatchError(key, targetType string) error {
	return fmt.Errorf("configctl config: key %q cannot be converted to %s: %w", key, targetType, config.ErrTypeMismatch)
}

func toString(key string, value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return typed, nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed), nil
	case int8:
		return strconv.FormatInt(int64(typed), 10), nil
	case int16:
		return strconv.FormatInt(int64(typed), 10), nil
	case int32:
		return strconv.FormatInt(int64(typed), 10), nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case uint:
		return strconv.FormatUint(uint64(typed), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(typed), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(typed), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(typed), 10), nil
	case uint64:
		return strconv.FormatUint(typed, 10), nil
	case uintptr:
		return strconv.FormatUint(uint64(typed), 10), nil
	case float32:
		return strconv.FormatFloat(float64(typed), 'g', -1, 32), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	default:
		return "", typeMismatchError(key, "string")
	}
}

func floatToInt(key string, f float64) (int, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < float64(math.MinInt) || f >= -float64(math.MinInt) {
		return 0, typeMismatchError(key, "int")
	}
	return int(f), nil
}

func toInt(key string, value any) (int, error) {
	switch typed := value.(type) {
	case int:
		return typed, nil
	case int8:
		return int(typed), nil
	case int16:
		return int(typed), nil
	case int32:
		return int(typed), nil
	case int64:
		if typed < math.MinInt || typed > math.MaxInt {
			return 0, typeMismatchError(key, "int")
		}
		return int(typed), nil
	case uint:
		if uint64(typed) > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(typed), nil
	case uint8:
		return int(typed), nil
	case uint16:
		return int(typed), nil
	case uint32:
		if uint64(typed) > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(typed), nil
	case uint64:
		if typed > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(typed), nil
	case uintptr:
		if uint64(typed) > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(typed), nil
	case float32:
		return floatToInt(key, float64(typed))
	case float64:
		return floatToInt(key, typed)
	case string:
		parsed, err := strconv.ParseInt(typed, 0, strconv.IntSize)
		if err != nil {
			return 0, typeMismatchError(key, "int")
		}
		return int(parsed), nil
	default:
		return 0, typeMismatchError(key, "int")
	}
}

func toBool(key string, value any) (bool, error) {
	switch typed := value.(type) {
	case bool:
		return typed, nil
	case string:
		parsed, err := strconv.ParseBool(typed)
		if err != nil {
			return false, typeMismatchError(key, "bool")
		}
		return parsed, nil
	default:
		return false, typeMismatchError(key, "bool")
	}
}

func toFloat64(key string, value any) (float64, error) {
	switch typed := value.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return 0, typeMismatchError(key, "float64")
		}
		return typed, nil
	case float32:
		f := float64(typed)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, typeMismatchError(key, "float64")
		}
		return f, nil
	case int:
		return float64(typed), nil
	case int8:
		return float64(typed), nil
	case int16:
		return float64(typed), nil
	case int32:
		return float64(typed), nil
	case int64:
		return float64(typed), nil
	case uint:
		return float64(typed), nil
	case uint8:
		return float64(typed), nil
	case uint16:
		return float64(typed), nil
	case uint32:
		return float64(typed), nil
	case uint64:
		return float64(typed), nil
	case uintptr:
		return float64(typed), nil
	case string:
		parsed, err := strconv.ParseFloat(typed, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0, typeMismatchError(key, "float64")
		}
		return parsed, nil
	default:
		return 0, typeMismatchError(key, "float64")
	}
}
