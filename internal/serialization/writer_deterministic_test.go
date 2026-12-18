package serialization

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func deterministicMapBytes(t *testing.T, value any) []byte {
	t.Helper()
	w := NewWriter(WriterOptions{Deterministic: true})
	require.NoError(t, w.Write(value).Err())
	return w.Bytes()
}

func assertDeterministicMapOrder[K comparable, V comparable](t *testing.T, source map[K]V, ordered []K) {
	t.Helper()
	data := deterministicMapBytes(t, source)
	// 预期顺序由测试给出；逐项使用既有字段格式构造预期帧，不另实现排序器。
	expected := NewWriter()
	expected.Write(uint32(len(source)))
	for _, key := range ordered {
		expected.Write(key, source[key])
	}
	require.NoError(t, expected.Err())
	require.Equal(t, expected.Bytes(), data)
	var decoded map[K]V
	r := NewReader(data)
	require.NoError(t, r.Read(&decoded))
	require.Equal(t, source, decoded)
	require.Equal(t, len(data), r.pos, "确定性模式沿用原有 map 字段格式")
}

func TestWriterDeterministicMap_EncodedKeyOrderAndRoundTrip(t *testing.T) {
	t.Run("string length prefix before text", func(t *testing.T) {
		assertDeterministicMapOrder(t, map[string]uint8{"bbb": 5, "aa": 3, "z": 2, "a": 1, "zz": 4}, []string{"a", "z", "aa", "zz", "bbb"})
	})
	t.Run("signed twos complement", func(t *testing.T) {
		assertDeterministicMapOrder(t, map[int16]string{-1: "minus-one", 256: "two-bytes", -32768: "minimum", 1: "one", 32767: "maximum", -2: "minus-two", 0: "zero"}, []int16{0, 1, 256, 32767, -32768, -2, -1})
	})
	t.Run("signed byte width", func(t *testing.T) {
		assertDeterministicMapOrder(t, map[int8]uint8{-1: 4, -128: 3, 1: 2, 0: 1}, []int8{0, 1, -128, -1})
	})
	t.Run("unsigned width", func(t *testing.T) {
		assertDeterministicMapOrder(t, map[uint64]uint8{math.MaxUint64: 4, 256: 3, 1: 2, 0: 1}, []uint64{0, 1, 256, math.MaxUint64})
	})
	t.Run("compound fields", func(t *testing.T) {
		type key struct {
			Flag uint8
			Name string
			Slot int16
		}
		ordered := []key{{0, "z", 1}, {0, "z", -1}, {0, "aa", 0}, {1, "a", 0}}
		source := map[key]uint8{ordered[3]: 4, ordered[1]: 2, ordered[2]: 3, ordered[0]: 1}
		assertDeterministicMapOrder(t, source, ordered)
	})
	t.Run("array encoded values", func(t *testing.T) {
		ordered := [][2]int8{{0, 1}, {0, -1}, {1, 0}, {-1, 0}}
		assertDeterministicMapOrder(t, map[[2]int8]string{ordered[3]: "four", ordered[1]: "two", ordered[0]: "one", ordered[2]: "three"}, ordered)
	})
	var absent map[string]uint16
	require.Equal(t, deterministicMapBytes(t, absent), deterministicMapBytes(t, map[string]uint16{}))
	assertDeterministicMapOrder(t, map[string]int{"one": -1}, []string{"one"})
}

func TestWriterDeterministicMap_InsertionOrderAndNestedMaps(t *testing.T) {
	makeSource := func(reverse bool) map[string]map[int16]string {
		source := make(map[string]map[int16]string, 32)
		for index := range 32 {
			id := index
			if reverse {
				id = 31 - index
			}
			inner := make(map[int16]string, 24)
			for item := range 24 {
				position := item
				if reverse {
					position = 23 - item
				}
				inner[int16(position-12)] = fmt.Sprintf("value-%d-%d", id, position)
			}
			source["key-"+strconv.Itoa(id)] = inner
		}
		return source
	}
	forward, reverse := makeSource(false), makeSource(true)
	expected := deterministicMapBytes(t, forward)
	for range 12 {
		require.Equal(t, expected, deterministicMapBytes(t, reverse), "嵌套 map 也必须独立规范排序")
		require.Equal(t, expected, deterministicMapBytes(t, forward), "同一 map 的随机遍历不能改变编码")
	}
	var decoded map[string]map[int16]string
	require.NoError(t, NewReader(expected).Read(&decoded))
	require.Equal(t, forward, decoded)
}

func TestWriterDeterministicMap_RejectsNaNKeysAndDuplicateEncoding(t *testing.T) {
	type compound struct{ Number float64 }
	for _, source := range []any{
		map[float32]uint8{float32(math.NaN()): 1},
		map[float32]uint8{float32(math.NaN()): 1, 1: 2},
		map[float64]uint8{math.NaN(): 1},
		map[float64]uint8{math.NaN(): 1, 1: 2},
		map[compound]uint8{{math.NaN()}: 1},
		map[compound]uint8{{math.NaN()}: 1, {1}: 2},
		map[[1]float64]uint8{{math.NaN()}: 1, {1}: 2},
	} {
		t.Run(fmt.Sprintf("%T/entries", source), func(t *testing.T) {
			w := NewWriter(WriterOptions{Deterministic: true})
			require.ErrorIs(t, w.Write(source).Err(), ErrNonCanonicalMapKey)
		})
	}
	first, second := int32(7), int32(7)
	source := map[*int32]string{&first: "first", &second: "second"}
	require.Len(t, source, 2, "Go 指针键不同，但按值编码不能产生重复键")
	w := NewWriter(WriterOptions{Deterministic: true})
	require.ErrorIs(t, w.Write(source).Err(), ErrNonCanonicalMapKey)
	before := bytes.Clone(w.Bytes())
	w.Write("must not append")
	require.Equal(t, before, w.Bytes(), "编码错误不能继续追加半份 map 后缀")
}

func TestWriterDeterministicMap_FloatZeroKeyNormalizationDoesNotChangeValues(t *testing.T) {
	negative := math.Copysign(0, -1)
	for _, count := range []int{1, 2} {
		positive64, negative64 := map[float64]uint8{0: 7}, map[float64]uint8{negative: 7}
		positive32, negative32 := map[float32]uint8{0: 7}, map[float32]uint8{float32(negative): 7}
		if count == 2 {
			positive64[1], negative64[1], positive32[1], negative32[1] = 8, 8, 8, 8
		}
		require.Equal(t, deterministicMapBytes(t, positive64), deterministicMapBytes(t, negative64))
		require.Equal(t, deterministicMapBytes(t, positive32), deterministicMapBytes(t, negative32))
	}
	type compound struct {
		Number float64
		Slot   uint8
	}
	positive := map[compound]string{{0, 1}: "one", {0, 2}: "two"}
	negativeKeys := map[compound]string{{negative, 1}: "one", {negative, 2}: "two"}
	require.Equal(t, deterministicMapBytes(t, positive), deterministicMapBytes(t, negativeKeys))
	nanBits := uint64(0x7ff8000000004321)
	values := map[string]float64{"negative-zero": negative, "nan": math.Float64frombits(nanBits)}
	var decoded map[string]float64
	require.NoError(t, NewReader(deterministicMapBytes(t, values)).Read(&decoded))
	require.Equal(t, math.Float64bits(negative), math.Float64bits(decoded["negative-zero"]))
	require.Equal(t, nanBits, math.Float64bits(decoded["nan"]))
	// 普通字段和键中的反射字段共享 Writer，但只有后者使用浮点规范化。
	standalone := NewWriter(WriterOptions{Deterministic: true})
	standalone.Write(negative, struct{ Value float64 }{negative})
	var scalar float64
	var field struct{ Value float64 }
	require.NoError(t, NewReader(standalone.Bytes()).Read(&scalar, &field))
	require.Equal(t, math.Float64bits(negative), math.Float64bits(scalar))
	require.Equal(t, math.Float64bits(negative), math.Float64bits(field.Value))
}

func TestWriterDeterministicMap_EncodingBudgets(t *testing.T) {
	source := map[[2]int8][]uint16{{-1, 0}: {1, 2}, {0, 1}: {3}}
	encoded := deterministicMapBytes(t, source)
	// 两条 map 记录、四个键数组元素、三个值切片元素，共九个集合元素。
	for _, test := range []struct {
		name   string
		limits EncodeLimits
		valid  bool
	}{
		{"exact bytes", EncodeLimits{MaxBytes: uint64(len(encoded))}, true},
		{"short bytes", EncodeLimits{MaxBytes: uint64(len(encoded) - 1)}, false},
		{"header bytes", EncodeLimits{MaxBytes: 3}, false},
		{"exact depth", EncodeLimits{MaxDepth: 2}, true},
		{"short depth", EncodeLimits{MaxDepth: 1}, false},
		{"exact elements", EncodeLimits{MaxElements: 9}, true},
		{"short elements", EncodeLimits{MaxElements: 8}, false},
		{"map admission elements", EncodeLimits{MaxElements: 1}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := NewWriter(WriterOptions{Deterministic: true, Limits: test.limits})
			w.Write(source)
			if test.valid {
				require.NoError(t, w.Err())
				require.Equal(t, encoded, w.Bytes())
			} else {
				require.ErrorIs(t, w.Err(), ErrEncodeLimit)
			}
			if test.limits.MaxBytes > 0 {
				require.LessOrEqual(t, uint64(len(w.Bytes())), test.limits.MaxBytes)
			}
			require.Zero(t, w.depth, "失败也必须归还递归深度")
		})
	}
	value := map[[1]uint8]uint8{{1}: 7}
	w := NewWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxElements: 4}})
	require.NoError(t, w.Write(value, value).Err())
	require.ErrorIs(t, w.Write(value).Err(), ErrEncodeLimit, "多次 Write 共用累计元素预算")
	w = NewWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxBytes: uint64(2 * len(deterministicMapBytes(t, value)))}})
	require.NoError(t, w.Write(value, value).Err())
	require.ErrorIs(t, w.Write(value).Err(), ErrEncodeLimit, "多次 Write 共用累计字节预算")
	cycle := map[string]any{}
	cycle["self"] = cycle
	w = NewWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxDepth: 8}})
	require.ErrorIs(t, w.Write(cycle).Err(), ErrEncodeLimit, "循环值必须在有限深度停止")
}

func TestWriterDeterministicMap_PoolResetAndReturnedBytesOwnership(t *testing.T) {
	value := map[[1]uint8]uint8{{1}: 7}
	w := GetWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxDepth: 2, MaxElements: 4, MaxBytes: 24}})
	require.NoError(t, w.Write(value, value).Err())
	require.ErrorIs(t, w.Write(value).Err(), ErrEncodeLimit)
	saved, expected := w.Bytes(), bytes.Clone(w.Bytes())
	PutWriter(w)
	require.Nil(t, w.buf)
	require.NoError(t, w.Err())
	require.Zero(t, w.options)
	require.Zero(t, w.depth)
	require.Zero(t, w.elements)
	require.False(t, w.canonicalKey)
	for range 24 {
		next := GetWriter()
		require.Zero(t, next.options)
		require.NoError(t, next.Write(map[string][]uint16{"large": make([]uint16, 64)}).Err(), "默认 Writer 不能继承上次的预算")
		PutWriter(next)
	}
	require.Equal(t, expected, saved, "Put 后既有字节不能被下一次编码复用")
	last := GetWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxBytes: 1}}, WriterOptions{})
	require.Zero(t, last.options, "多份选项由最后一份决定")
	require.NoError(t, last.Write("unlimited").Err())
	PutWriter(last)
	defaults := GetWriter(WriterOptions{Deterministic: true})
	require.Positive(t, defaults.options.Limits.MaxDepth)
	require.Positive(t, defaults.options.Limits.MaxElements)
	require.Zero(t, defaults.elements)
	PutWriter(defaults)
}

type retainedDeterministicValue struct {
	ID       uint32
	Label    string
	captured *[]*retainedDeterministicValue
}

func (v *retainedDeterministicValue) Encode(w *Writer, message any) error {
	actual := message.(*retainedDeterministicValue)
	if actual.captured != nil {
		*actual.captured = append(*actual.captured, actual)
	}
	return w.Write(actual.ID, actual.Label).Err()
}
func (v *retainedDeterministicValue) Decode(r *Reader, message any) error {
	actual := message.(*retainedDeterministicValue)
	return r.Read(&actual.ID, &actual.Label)
}

func TestWriterDeterministicMap_CustomCodecCapturedInstancesRemainOwned(t *testing.T) {
	for _, keys := range []bool{false, true} {
		t.Run(map[bool]string{false: "values", true: "keys"}[keys], func(t *testing.T) {
			makeSource := func(base uint32, captured *[]*retainedDeterministicValue) any {
				values := make(map[string]retainedDeterministicValue, 24)
				keyed := make(map[retainedDeterministicValue]uint32, 24)
				for index := range uint32(24) {
					value := retainedDeterministicValue{ID: base + index, Label: "item-" + strconv.Itoa(int(base+index)), captured: captured}
					if keys {
						keyed[value] = index
					} else {
						values[strconv.Itoa(int(index))] = value
					}
				}
				if keys {
					return keyed
				}
				return values
			}
			var captured []*retainedDeterministicValue
			first := GetWriter(WriterOptions{Deterministic: true})
			require.NoError(t, first.Write(makeSource(0, &captured)).Err())
			require.Len(t, captured, 24)
			expected := make(map[*retainedDeterministicValue]retainedDeterministicValue, 24)
			for _, actual := range captured {
				expected[actual] = *actual
			}
			PutWriter(first)
			for round := range uint32(12) {
				var later []*retainedDeterministicValue
				next := GetWriter(WriterOptions{Deterministic: true})
				require.NoError(t, next.Write(makeSource((round+1)*100, &later)).Err())
				require.Len(t, later, 24)
				PutWriter(next)
			}
			for actual, original := range expected {
				require.Equal(t, original, *actual, "Codec 保存的真实键值快照不能被后续 map 编码覆盖")
			}
		})
	}
}
