package vivid

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"reflect"
	"strings"

	"github.com/kercylan98/vivid/internal/serialization"
)

const (
	virtualKeyBinaryPrefix       = "vk1_"
	virtualKeyMaxDepth           = 16
	virtualKeyMaxElements        = 256
	virtualKeyMaxTypeBytes       = 16 << 10
	virtualKeyMaxAllocationBytes = 64 << 10
)

// 默认身份只处理显式字段值，不调用消息 Codec，也不把指针地址或动态类型作为身份。
// nil 与空集合沿用字段协议规范化为同一身份；格式或字段布局变更须使用新的 kind。
func defaultVirtualActorKeyCodec[K any](kind string) (VirtualActorKeyCodec[K], error) {
	typ := reflect.TypeFor[K]()
	if err := validateDefaultVirtualKeyType(typ, make(map[reflect.Type]bool), make(map[reflect.Type]uint32), 0); err != nil {
		return VirtualActorKeyCodec[K]{}, err
	}
	if typ.Kind() == reflect.String {
		return VirtualActorKeyCodec[K]{
			Encode: func(key K) (string, error) { return reflect.ValueOf(key).String(), nil },
			Decode: func(name string) (key K, err error) {
				reflect.ValueOf(&key).Elem().SetString(name)
				return key, nil
			},
		}, nil
	}
	// 前缀与 RawURL 字符均不增加 PathEscape 长度，按完整归属键预算精确反推二进制上限。
	nameBudget := max(0, 1024-len("virtual:")-len(url.PathEscape(kind))-1)
	byteBudget := base64.RawURLEncoding.DecodedLen(max(0, nameBudget-len(virtualKeyBinaryPrefix)))
	return VirtualActorKeyCodec[K]{
		Encode: func(key K) (string, error) {
			writer := serialization.GetWriter(serialization.WriterOptions{
				Deterministic: true,
				Limits:        serialization.EncodeLimits{MaxDepth: virtualKeyMaxDepth, MaxElements: virtualKeyMaxElements, MaxBytes: uint64(max(1, byteBudget))},
			})
			defer serialization.PutWriter(writer)
			if err := writer.Write(key).Err(); err != nil {
				return "", err
			}
			if len(writer.Bytes()) > byteBudget || len(virtualKeyBinaryPrefix) > nameBudget {
				return "", serialization.ErrEncodeLimit
			}
			return virtualKeyBinaryPrefix + base64.RawURLEncoding.EncodeToString(writer.Bytes()), nil
		},
		Decode: func(name string) (key K, err error) {
			if !strings.HasPrefix(name, virtualKeyBinaryPrefix) || len(name) > nameBudget {
				return key, fmt.Errorf("invalid default virtual key format or size")
			}
			data, err := base64.RawURLEncoding.Strict().DecodeString(name[len(virtualKeyBinaryPrefix):])
			if err != nil || len(data) > byteBudget {
				return key, fmt.Errorf("invalid default virtual key encoding")
			}
			reader := serialization.GetReader(data, serialization.DecodeLimits{
				MaxDepth: virtualKeyMaxDepth, MaxElements: virtualKeyMaxElements, MaxAllocationBytes: virtualKeyMaxAllocationBytes,
			})
			defer serialization.PutReader(reader)
			err = reader.Read(&key)
			return key, err
		},
	}, nil
}

// 类型检查只在创建描述符时执行一次；配置校验读取其结果，不在消息投递路径扫描反射类型。
func validateDefaultVirtualKeyType(typ reflect.Type, visiting map[reflect.Type]bool, validated map[reflect.Type]uint32, depth uint32) (err error) {
	if depth > virtualKeyMaxDepth || visiting[typ] {
		return fmt.Errorf("default virtual key type %v is recursive or too deeply nested", typ)
	}
	if checkedDepth, ok := validated[typ]; ok && depth <= checkedDepth {
		return nil
	}
	// 同一嵌套类型可出现在多个字段，只复核首次遇到的更深位置，避免配置检查按字段组合指数展开。
	defer func() {
		if err == nil {
			validated[typ] = max(validated[typ], depth)
		}
	}()
	if typ.Size() > virtualKeyMaxTypeBytes {
		return fmt.Errorf("default virtual key type %v exceeds static size budget", typ)
	}
	encoder, decoder := reflect.TypeFor[serialization.MessageEncoder](), reflect.TypeFor[serialization.MessageDecoder]()
	if typ.Implements(encoder) || typ.Implements(decoder) || reflect.PointerTo(typ).Implements(encoder) || reflect.PointerTo(typ).Implements(decoder) {
		return fmt.Errorf("default virtual key type %v has a message Codec; provide an explicit key Codec", typ)
	}
	switch typ.Kind() {
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return nil
	case reflect.Struct, reflect.Array, reflect.Slice, reflect.Map:
		visiting[typ] = true
		defer delete(visiting, typ)
	default:
		return fmt.Errorf("default virtual key type %v is unsupported; provide an explicit key Codec", typ)
	}
	switch typ.Kind() {
	case reflect.Struct:
		if typ.NumField() > virtualKeyMaxElements {
			return fmt.Errorf("default virtual key type %v has too many fields", typ)
		}
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if !field.IsExported() || field.Name == "_" {
				return fmt.Errorf("default virtual key type %v contains non-exported field %s", typ, field.Name)
			}
			if err := validateDefaultVirtualKeyType(field.Type, visiting, validated, depth+1); err != nil {
				return err
			}
		}
	case reflect.Map:
		switch typ.Key().Kind() {
		case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		default:
			return fmt.Errorf("default virtual map key %v requires a bool, string or integer key", typ.Key())
		}
		if err := validateDefaultVirtualKeyType(typ.Key(), visiting, validated, depth+1); err != nil {
			return err
		}
		return validateDefaultVirtualKeyType(typ.Elem(), visiting, validated, depth+1)
	default:
		return validateDefaultVirtualKeyType(typ.Elem(), visiting, validated, depth+1)
	}
	return nil
}
