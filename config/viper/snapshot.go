package viper

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/CXeon/tiles/config"
	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// snapshot 保存单次从主配置文件解析得到的不可变配置树（键名已按 viper 语义转为小写）。
// 所有对外读取均通过深拷贝与局部 envResolver 合成有效值，绝不原地修改 fileData。
type snapshot struct {
	fileData map[string]any
}

// loadFileSnapshot 使用全新局部 viper 实例一次性加载主配置文件，返回不可变快照与绝对规范路径。
// 若配置解析失败，返回不含原始文件内容的脱敏错误。
func loadFileSnapshot(cfg Config) (*snapshot, string, error) {
	if cfg.ConfigName == "" {
		return nil, "", errors.New("viper config: ConfigName is required")
	}

	v := viper.New()
	if len(cfg.ConfigPaths) == 0 {
		v.AddConfigPath(".")
	} else {
		for _, p := range cfg.ConfigPaths {
			v.AddConfigPath(p)
		}
	}

	configType := cfg.ConfigType
	if configType == "" {
		configType = "yaml"
	}

	v.SetConfigName(cfg.ConfigName)
	v.SetConfigType(configType)

	if err := v.ReadInConfig(); err != nil {
		return nil, "", sanitizeReadError(err)
	}

	used := v.ConfigFileUsed()
	if used == "" {
		return nil, "", errors.New("viper config: resolved config file path is empty")
	}
	resolvedFile, err := filepath.Abs(used)
	if err != nil {
		return nil, "", fmt.Errorf("viper config: resolve config file path: %w", err)
	}

	return &snapshot{fileData: extractSettings(v)}, resolvedFile, nil
}

// loadFileSnapshotAt 按精确路径使用全新局部 viper 实例一次性重载配置文件。
// 若配置解析失败，返回不含原始文件内容的脱敏错误。
func loadFileSnapshotAt(path, configType string) (*snapshot, error) {
	if path == "" {
		return nil, errors.New("viper config: config file path is required")
	}

	v := viper.New()
	v.SetConfigFile(path)
	if configType != "" {
		v.SetConfigType(configType)
	}

	if err := v.ReadInConfig(); err != nil {
		return nil, sanitizeReadError(err)
	}

	return &snapshot{fileData: extractSettings(v)}, nil
}

// extractSettings 通过 v.AllKeys() 配合 v.Get(key) 构建不可变配置树。
// 相较于 viper.AllSettings()（会跳过 value == nil 的键），此方法保留 YAML 显式声明的 null 叶子键，
// 以便 Has/Get/UnmarshalKey 与 env 覆盖在 null 占位项上保持一致语义。
func extractSettings(v *viper.Viper) map[string]any {
	dst := make(map[string]any)
	for _, key := range v.AllKeys() {
		parts := strings.Split(key, ".")
		curr := dst
		valid := true
		for _, part := range parts[:len(parts)-1] {
			if part == "" {
				valid = false
				break
			}
			p := strings.ToLower(part)
			next, ok := curr[p]
			if !ok {
				child := make(map[string]any)
				curr[p] = child
				curr = child
				continue
			}
			child, ok := next.(map[string]any)
			if !ok {
				valid = false
				break
			}
			curr = child
		}
		if !valid {
			continue
		}
		last := strings.ToLower(parts[len(parts)-1])
		if last == "" {
			continue
		}
		curr[last] = normalizeValue(v.Get(key))
	}
	return dst
}

func sanitizeReadError(err error) error {
	var parseErr viper.ConfigParseError
	if errors.As(err, &parseErr) {
		return errors.New("viper config: parse config file failed")
	}
	return fmt.Errorf("viper config: read config file: %w", err)
}

func normalizeMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[strings.ToLower(k)] = normalizeValue(v)
	}
	return dst
}

func normalizeValue(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case map[string]any:
		return normalizeMap(val)
	case map[any]any:
		dst := make(map[string]any, len(val))
		for k, item := range val {
			dst[strings.ToLower(fmt.Sprint(k))] = normalizeValue(item)
		}
		return dst
	case []any:
		if val == nil {
			return nil
		}
		dst := make([]any, len(val))
		for i, item := range val {
			dst[i] = normalizeValue(item)
		}
		return dst
	default:
		return cloneReflectContainer(v, normalizeValue)
	}
}

func cloneValue(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case map[string]any:
		if val == nil {
			return nil
		}
		dst := make(map[string]any, len(val))
		for k, item := range val {
			dst[k] = cloneValue(item)
		}
		return dst
	case []any:
		if val == nil {
			return nil
		}
		dst := make([]any, len(val))
		for i, item := range val {
			dst[i] = cloneValue(item)
		}
		return dst
	default:
		return cloneReflectContainer(v, cloneValue)
	}
}

func cloneReflectContainer(v any, recurse func(any) any) any {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		elemType := rv.Type().Elem()
		elems := make([]any, rv.Len())
		allAssignable := true
		for i := range rv.Len() {
			elem := recurse(rv.Index(i).Interface())
			elems[i] = elem
			if elem != nil && !reflect.TypeOf(elem).AssignableTo(elemType) {
				allAssignable = false
			}
		}
		if !allAssignable {
			return elems
		}
		dst := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		for i, elem := range elems {
			if elem != nil {
				dst.Index(i).Set(reflect.ValueOf(elem))
			}
		}
		return dst.Interface()
	case reflect.Map:
		if rv.IsNil() {
			return v
		}
		elemType := rv.Type().Elem()
		type mapEntry struct {
			key reflect.Value
			val any
		}
		entries := make([]mapEntry, 0, rv.Len())
		allAssignable := true
		iter := rv.MapRange()
		for iter.Next() {
			keyCopy := reflect.New(iter.Key().Type()).Elem()
			keyCopy.Set(iter.Key())
			elem := recurse(iter.Value().Interface())
			entries = append(entries, mapEntry{key: keyCopy, val: elem})
			if elem != nil && !reflect.TypeOf(elem).AssignableTo(elemType) {
				allAssignable = false
			}
		}
		if !allAssignable {
			dst := make(map[string]any, len(entries))
			for _, entry := range entries {
				dst[strings.ToLower(fmt.Sprint(entry.key.Interface()))] = entry.val
			}
			return dst
		}
		dst := reflect.MakeMapWithSize(rv.Type(), len(entries))
		for _, entry := range entries {
			if entry.val != nil {
				dst.SetMapIndex(entry.key, reflect.ValueOf(entry.val))
			} else {
				dst.SetMapIndex(entry.key, reflect.Zero(elemType))
			}
		}
		return dst.Interface()
	default:
		return v
	}
}

// lookup 按 "." 分段并在每段转小写后逐级查找 fileData。
// 任意空段或空路径均视为不存在。
func (s *snapshot) lookup(key string) (any, bool) {
	if s == nil || s.fileData == nil || key == "" {
		return nil, false
	}

	parts := strings.Split(key, ".")
	curr := any(s.fileData)
	for _, part := range parts {
		if part == "" {
			return nil, false
		}
		m, ok := curr.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[strings.ToLower(part)]
		if !exists {
			return nil, false
		}
		curr = next
	}
	return curr, true
}

func (s *snapshot) has(key string) bool {
	_, ok := s.lookup(key)
	return ok
}

// materializeMap 深拷贝对象容器并对其下所有叶子路径应用 env 覆盖，
// 保证容器节点自身不会被同名标量环境变量替换。
func materializeMap(prefix string, src map[string]any, env *envResolver) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		childPath := k
		if prefix != "" {
			childPath = prefix + "." + k
		}
		if subMap, ok := v.(map[string]any); ok {
			dst[k] = materializeMap(childPath, subMap, env)
			continue
		}
		if envVal, ok := env.lookup(childPath); ok {
			dst[k] = envVal
			continue
		}
		dst[k] = cloneValue(v)
	}
	return dst
}

func (s *snapshot) get(key string, env *envResolver) (any, error) {
	raw, ok := s.lookup(key)
	if !ok {
		return nil, config.ErrKeyNotFound
	}

	normalizedKey := strings.ToLower(key)
	if m, isMap := raw.(map[string]any); isMap {
		return materializeMap(normalizedKey, m, env), nil
	}
	if envVal, found := env.lookup(normalizedKey); found {
		return envVal, nil
	}
	return cloneValue(raw), nil
}

func (s *snapshot) getString(key string, env *envResolver) (string, error) {
	val, err := s.get(key, env)
	if err != nil {
		return "", err
	}
	return toString(key, val)
}

func (s *snapshot) getInt(key string, env *envResolver) (int, error) {
	val, err := s.get(key, env)
	if err != nil {
		return 0, err
	}
	return toInt(key, val)
}

func (s *snapshot) getBool(key string, env *envResolver) (bool, error) {
	val, err := s.get(key, env)
	if err != nil {
		return false, err
	}
	return toBool(key, val)
}

func (s *snapshot) getFloat64(key string, env *envResolver) (float64, error) {
	val, err := s.get(key, env)
	if err != nil {
		return 0, err
	}
	return toFloat64(key, val)
}

func typeMismatchError(key, targetType string) error {
	return fmt.Errorf("viper config: key %q cannot be converted to %s: %w", key, targetType, config.ErrTypeMismatch)
}

func toString(key string, val any) (string, error) {
	switch v := val.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case int:
		return strconv.Itoa(v), nil
	case int8:
		return strconv.FormatInt(int64(v), 10), nil
	case int16:
		return strconv.FormatInt(int64(v), 10), nil
	case int32:
		return strconv.FormatInt(int64(v), 10), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case uint:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint64:
		return strconv.FormatUint(v, 10), nil
	case uintptr:
		return strconv.FormatUint(uint64(v), 10), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32), nil
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), nil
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

func toInt(key string, val any) (int, error) {
	switch v := val.(type) {
	case int:
		return v, nil
	case int8:
		return int(v), nil
	case int16:
		return int(v), nil
	case int32:
		return int(v), nil
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, typeMismatchError(key, "int")
		}
		return int(v), nil
	case uint:
		if uint64(v) > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(v), nil
	case uint8:
		return int(v), nil
	case uint16:
		return int(v), nil
	case uint32:
		if uint64(v) > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(v), nil
	case uint64:
		if v > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(v), nil
	case uintptr:
		if uint64(v) > uint64(math.MaxInt) {
			return 0, typeMismatchError(key, "int")
		}
		return int(v), nil
	case float32:
		return floatToInt(key, float64(v))
	case float64:
		return floatToInt(key, v)
	case string:
		n, err := strconv.ParseInt(v, 0, strconv.IntSize)
		if err != nil {
			return 0, typeMismatchError(key, "int")
		}
		return int(n), nil
	default:
		return 0, typeMismatchError(key, "int")
	}
}

func toBool(key string, val any) (bool, error) {
	switch v := val.(type) {
	case bool:
		return v, nil
	case string:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return false, typeMismatchError(key, "bool")
		}
		return b, nil
	default:
		return false, typeMismatchError(key, "bool")
	}
}

func toFloat64(key string, val any) (float64, error) {
	switch v := val.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, typeMismatchError(key, "float64")
		}
		return v, nil
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, typeMismatchError(key, "float64")
		}
		return f, nil
	case int:
		return float64(v), nil
	case int8:
		return float64(v), nil
	case int16:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case uint:
		return float64(v), nil
	case uint8:
		return float64(v), nil
	case uint16:
		return float64(v), nil
	case uint32:
		return float64(v), nil
	case uint64:
		return float64(v), nil
	case uintptr:
		return float64(v), nil
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, typeMismatchError(key, "float64")
		}
		return f, nil
	default:
		return 0, typeMismatchError(key, "float64")
	}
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

func (s *snapshot) unmarshal(v any, env *envResolver) error {
	var data map[string]any
	if s != nil && s.fileData != nil {
		data = materializeMap("", s.fileData, env)
	} else {
		data = make(map[string]any)
	}
	if err := decodeInto(data, v); err != nil {
		return fmt.Errorf("%w: decode into %T", ErrDecodeConfig, v)
	}
	return nil
}

func (s *snapshot) unmarshalKey(key string, v any, env *envResolver) error {
	val, err := s.get(key, env)
	if err != nil {
		return err
	}
	if val == nil {
		return config.ErrKeyNotFound
	}
	if err := decodeInto(val, v); err != nil {
		return fmt.Errorf("%w: key %q decode into %T", ErrDecodeConfig, key, v)
	}
	return nil
}

func flattenLeaves(prefix string, src map[string]any, out map[string]any) {
	for k, v := range src {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if subMap, ok := v.(map[string]any); ok {
			flattenLeaves(path, subMap, out)
			continue
		}
		out[path] = v
	}
}

// diffSnapshots 对比两个快照在当前 envResolver 覆盖下的有效叶子值差异。
// 返回的 ChangeEvent 仅含 Key 与 ChangeType（按 Key 升序排列）；若无有效变更则返回 nil。
func diffSnapshots(oldSnap, newSnap *snapshot, env *envResolver) *config.ChangeEvent {
	oldLeaves := make(map[string]any)
	if oldSnap != nil && oldSnap.fileData != nil {
		flattenLeaves("", oldSnap.fileData, oldLeaves)
	}

	newLeaves := make(map[string]any)
	if newSnap != nil && newSnap.fileData != nil {
		flattenLeaves("", newSnap.fileData, newLeaves)
	}

	keySet := make(map[string]struct{}, len(oldLeaves)+len(newLeaves))
	for k := range oldLeaves {
		keySet[k] = struct{}{}
	}
	for k := range newLeaves {
		keySet[k] = struct{}{}
	}

	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var changes []config.Change
	for _, k := range keys {
		oldVal, inOld := oldLeaves[k]
		newVal, inNew := newLeaves[k]

		switch {
		case !inOld && inNew:
			changes = append(changes, config.Change{Key: k, ChangeType: config.ChangeTypeAdded})
		case inOld && !inNew:
			changes = append(changes, config.Change{Key: k, ChangeType: config.ChangeTypeDeleted})
		default:
			if _, overridden := env.lookup(k); overridden {
				continue
			}
			if !reflect.DeepEqual(oldVal, newVal) {
				changes = append(changes, config.Change{Key: k, ChangeType: config.ChangeTypeModified})
			}
		}
	}

	if len(changes) == 0 {
		return nil
	}
	return &config.ChangeEvent{Changes: changes}
}
