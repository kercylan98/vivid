package vivid_test

import (
	"encoding/base64"
	"encoding/binary"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func defaultKeyRoundtrip[K any](t *testing.T, key K) (K, string) {
	t.Helper()
	kind := vivid.NewVirtualActorKind[K]("default.v1")
	require.NoError(t, kind.Validate())
	ref, err := kind.Ref(new(keyTestCluster), key)
	require.NoError(t, err)
	decoded, err := (vivid.VirtualActorActivation{Kind: kind.Kind(), Name: ref.GetPath()}).Key(kind)
	require.NoError(t, err)
	return decoded, ref.GetPath()
}

func TestVirtualKeyDefault_ScalarsAndCompositeValues(t *testing.T) {
	for _, key := range []int64{-1 << 63, -1, 0, 42, 1<<63 - 1} {
		decoded, name := defaultKeyRoundtrip(t, key)
		require.Equal(t, key, decoded)
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], uint64(key))
		require.Equal(t, "vk1_"+base64.RawURLEncoding.EncodeToString(encoded[:]), name)
	}
	for _, key := range []uint64{0, 1, ^uint64(0)} {
		decoded, _ := defaultKeyRoundtrip(t, key)
		require.Equal(t, key, decoded)
	}
	boolean, _ := defaultKeyRoundtrip(t, true)
	require.True(t, boolean)
	type tenant string
	text, name := defaultKeyRoundtrip(t, tenant("租户/a:42"))
	require.Equal(t, tenant("租户/a:42"), text)
	require.Equal(t, "租户/a:42", name, "string 及命名 string 保留原有名称")
	type identity struct {
		Tenant string
		Number uint64
		Flags  [2]bool
		Labels map[string][]int16
	}
	key := identity{Tenant: "租户", Number: 42, Flags: [2]bool{true, false}, Labels: map[string][]int16{"b": {-2}, "a": {1, 3}}}
	decoded, name := defaultKeyRoundtrip(t, key)
	require.Equal(t, key, decoded)
	require.True(t, strings.HasPrefix(name, "vk1_"))
	for range 32 {
		_, current := defaultKeyRoundtrip(t, identity{Tenant: key.Tenant, Number: 42, Flags: key.Flags, Labels: map[string][]int16{"a": {1, 3}, "b": {-2}}})
		require.Equal(t, name, current, "map 插入顺序不改变身份")
	}
	signed, _ := defaultKeyRoundtrip(t, map[int64]string{-3: "a", 5: "b"})
	require.Equal(t, map[int64]string{-3: "a", 5: "b"}, signed)
	unsigned, _ := defaultKeyRoundtrip(t, map[uint32]int{9: 3, 2: -4})
	require.Equal(t, map[uint32]int{9: 3, 2: -4}, unsigned)
	bools, _ := defaultKeyRoundtrip(t, map[bool]string{true: "yes", false: "no"})
	require.Equal(t, map[bool]string{true: "yes", false: "no"}, bools)
}

func TestVirtualKeyDefault_IndependentOwnershipAndEmptyNormalization(t *testing.T) {
	type key struct{ Parts map[string][]byte }
	kind := vivid.NewVirtualActorKind[key]("worker")
	source := key{Parts: map[string][]byte{"one": []byte("original")}}
	ref, err := kind.Ref(new(keyTestCluster), source)
	require.NoError(t, err)
	source.Parts["one"][0] = 'x'
	activation := vivid.VirtualActorActivation{Kind: kind.Kind(), Name: ref.GetPath()}
	first, err := activation.Key(kind)
	require.NoError(t, err)
	first.Parts["one"][0] = 'y'
	second, err := activation.Key(kind)
	require.NoError(t, err)
	require.Equal(t, "original", string(second.Parts["one"]))
	_, nilSlice := defaultKeyRoundtrip(t, []uint16(nil))
	_, emptySlice := defaultKeyRoundtrip(t, []uint16{})
	require.Equal(t, nilSlice, emptySlice)
	_, nilMap := defaultKeyRoundtrip(t, map[string]int(nil))
	_, emptyMap := defaultKeyRoundtrip(t, map[string]int{})
	require.Equal(t, nilMap, emptyMap, "默认协议明确将 nil 与空集合规范化为同一身份")
}

type defaultKeyRecursive struct{ Children []defaultKeyRecursive }
type defaultKeyCustom struct{ Value uint64 }

func (*defaultKeyCustom) Encode(*vivid.Writer, any) error { panic("must not execute custom Codec") }
func (*defaultKeyCustom) Decode(*vivid.Reader, any) error { panic("must not execute custom Codec") }

func assertUnsupportedDefaultKey[K any](t *testing.T) {
	t.Helper()
	kind := vivid.NewVirtualActorKind[K]("worker")
	require.ErrorIs(t, kind.Validate(), vivid.ErrorIllegalArgument, "type %v", reflect.TypeFor[K]())
}

func TestVirtualKeyDefault_RejectsAmbiguousAndHiddenTypes(t *testing.T) {
	assertUnsupportedDefaultKey[*int](t)
	assertUnsupportedDefaultKey[any](t)
	assertUnsupportedDefaultKey[float32](t)
	assertUnsupportedDefaultKey[complex128](t)
	assertUnsupportedDefaultKey[uintptr](t)
	assertUnsupportedDefaultKey[unsafe.Pointer](t)
	assertUnsupportedDefaultKey[chan int](t)
	assertUnsupportedDefaultKey[func()](t)
	assertUnsupportedDefaultKey[struct {
		Visible int
		hidden  int
	}](t)
	assertUnsupportedDefaultKey[struct{ _ int }](t)
	assertUnsupportedDefaultKey[struct{ Nested *int }](t)
	assertUnsupportedDefaultKey[map[float64]int](t)
	assertUnsupportedDefaultKey[map[[2]int]int](t)
	assertUnsupportedDefaultKey[[]any](t)
	assertUnsupportedDefaultKey[defaultKeyRecursive](t)
	assertUnsupportedDefaultKey[defaultKeyCustom](t)
	assertUnsupportedDefaultKey[time.Time](t)
	assertUnsupportedDefaultKey[[1 << 20]byte](t)
	codec := vivid.VirtualActorKeyCodec[float64]{Encode: func(float64) (string, error) { return "canonical", nil }, Decode: func(string) (float64, error) { return 0, nil }}
	kind := vivid.NewVirtualActorKind("float-explicit", codec)
	require.NoError(t, kind.Validate(), "显式业务 Codec 可自行定义被默认规则拒绝的类型")
}

func TestVirtualKeyDefault_ExactIdentityAndResourceBudgets(t *testing.T) {
	type key struct{ Value string }
	kind := vivid.NewVirtualActorKind[key]("k")
	nameBytes := 1024 - len("virtual:") - len(kind.Kind()) - 1 - len("vk1_")
	dataBytes := base64.RawURLEncoding.DecodedLen(nameBytes)
	ref, err := kind.Ref(new(keyTestCluster), key{Value: strings.Repeat("a", dataBytes-4)})
	require.NoError(t, err, "不能用固定 700B 预算拒绝仍可装入完整身份的值")
	require.LessOrEqual(t, len("virtual:")+len(kind.Kind())+1+len(ref.GetPath()), 1024)
	_, err = kind.Ref(new(keyTestCluster), key{Value: strings.Repeat("a", dataBytes-3)})
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	require.ErrorIs(t, err, serialization.ErrEncodeLimit)
	collection := vivid.NewVirtualActorKind[[]struct{}]("worker")
	_, err = collection.Ref(new(keyTestCluster), make([]struct{}, 257))
	require.ErrorIs(t, err, serialization.ErrEncodeLimit, "零大小元素也受累计元素预算限制")
	writer := serialization.NewWriter()
	writer.Write(uint32(257))
	badName := "vk1_" + base64.RawURLEncoding.EncodeToString(writer.Bytes())
	_, err = (vivid.VirtualActorActivation{Kind: collection.Kind(), Name: badName}).Key(collection)
	require.ErrorIs(t, err, vivid.ErrDecodeLimit)
}

func TestVirtualKeyDefault_RejectsMalformedAndNoncanonicalNames(t *testing.T) {
	kind := vivid.NewVirtualActorKind[int64]("worker")
	valid, err := kind.Ref(new(keyTestCluster), 42)
	require.NoError(t, err)
	for _, name := range []string{"42", "vk2_", "vk1_!", "vk1_", valid.GetPath() + "=", valid.GetPath() + "AAAA", "vk1_" + strings.Repeat("A", 1024)} {
		decoded, err := (vivid.VirtualActorActivation{Kind: kind.Kind(), Name: name}).Key(kind)
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument, name)
		require.Zero(t, decoded)
	}
	boolean := vivid.NewVirtualActorKind[bool]("boolean")
	_, err = (vivid.VirtualActorActivation{Kind: boolean.Kind(), Name: "vk1_" + base64.RawURLEncoding.EncodeToString([]byte{2})}).Key(boolean)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument, "非规范 bool 字节不能产生另一条 true 身份")
}
