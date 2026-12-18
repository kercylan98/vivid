package serialization

import (
	"bytes"
	"cmp"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
)

type mapKeyOrder uint8

const (
	mapKeyBytes mapKeyOrder = iota
	mapKeyNumber
	mapKeyString
)

type mapEncodePlan struct {
	pairs      reflect.Type
	order      mapKeyOrder
	reusable   bool
	smallPairs sync.Pool
}

var mapEncodePlans sync.Map
var mapCallbackFreeTypes sync.Map

func loadMapEncodePlan(typ reflect.Type) *mapEncodePlan {
	if plan, ok := mapEncodePlans.Load(typ); ok {
		return plan.(*mapEncodePlan)
	}
	plan := &mapEncodePlan{pairs: reflect.SliceOf(reflect.StructOf([]reflect.StructField{
		{Name: "Key", Type: typ.Key()}, {Name: "Value", Type: typ.Elem()},
	}))}
	plan.reusable = plan.pairs.Elem().Size()*16 <= 64<<10 &&
		mapTypeWithoutCallbacks(typ.Key(), make(map[reflect.Type]bool)) &&
		mapTypeWithoutCallbacks(typ.Elem(), make(map[reflect.Type]bool))
	switch typ.Key().Kind() {
	case reflect.String:
		plan.order = mapKeyString
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		plan.order = mapKeyNumber
	}
	actual, _ := mapEncodePlans.LoadOrStore(typ, plan)
	return actual.(*mapEncodePlan)
}

// 只复用整个可达类型图均不会调用用户 Codec 的小快照；接口和递归类型保守退出。
// 判断与 writeReflect/writeStruct 的回调规则一致，不把可被回调保存的实例归还池。
func mapTypeWithoutCallbacks(typ reflect.Type, visiting map[reflect.Type]bool) (pure bool) {
	if cached, ok := mapCallbackFreeTypes.Load(typ); ok {
		return cached.(bool)
	}
	if typ == timeType {
		return true
	}
	if visiting[typ] {
		return false
	}
	visiting[typ] = true
	defer delete(visiting, typ)
	defer func() { mapCallbackFreeTypes.Store(typ, pure) }()
	switch typ.Kind() {
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return true
	case reflect.Struct:
		layout := loadStructLayout(typ)
		if layout.custom {
			return false
		}
		for _, field := range layout.fields {
			if !mapTypeWithoutCallbacks(typ.Field(field).Type, visiting) {
				return false
			}
		}
		return true
	case reflect.Array, reflect.Slice, reflect.Ptr:
		return mapTypeWithoutCallbacks(typ.Elem(), visiting)
	case reflect.Map:
		return mapTypeWithoutCallbacks(typ.Key(), visiting) && mapTypeWithoutCallbacks(typ.Elem(), visiting)
	}
	return false
}

type mapPairBuffer struct{ pairs reflect.Value }

func (p *mapEncodePlan) borrowPairs(n int) *mapPairBuffer {
	if existing := p.smallPairs.Get(); existing != nil {
		buffer := existing.(*mapPairBuffer)
		buffer.pairs.SetLen(n)
		return buffer
	}
	// 使用可设置的切片变量，后续 SetLen 不再分配反射切片头。
	pairs := reflect.New(p.pairs).Elem()
	pairs.Set(reflect.MakeSlice(p.pairs, n, 16))
	return &mapPairBuffer{pairs: pairs}
}

func (p *mapEncodePlan) releasePairs(buffer *mapPairBuffer) {
	buffer.pairs.Clear()
	p.smallPairs.Put(buffer)
}

// 排序表只保留序号及比较值；可能交给业务 Codec 的键值快照不归还对象池。
// 无用户回调的小快照才允许清空复用，Codec 保存的实例不会被下一次编码覆盖。
type mapOrderEntry struct {
	number     uint64
	text       string
	start, end int
}

type mapOrderBuffer struct {
	entries []mapOrderEntry
	order   []int
}

var mapOrderPool = sync.Pool{New: func() any { return new(mapOrderBuffer) }}

func borrowMapOrder(n int) *mapOrderBuffer {
	if n > 4096 {
		return &mapOrderBuffer{entries: make([]mapOrderEntry, n), order: make([]int, n)}
	}
	b := mapOrderPool.Get().(*mapOrderBuffer)
	if cap(b.entries) < n {
		b.entries = make([]mapOrderEntry, n)
	} else {
		b.entries = b.entries[:n]
	}
	if cap(b.order) < n {
		b.order = make([]int, n)
	} else {
		b.order = b.order[:n]
	}
	return b
}

func releaseMapOrder(b *mapOrderBuffer) {
	clear(b.entries)
	if cap(b.entries) <= 4096 {
		mapOrderPool.Put(b)
	}
}

func (w *Writer) writeDeterministicMap(v reflect.Value) {
	n := v.Len()
	w.writeLength(n)
	if w.err != nil || n == 0 {
		return
	}
	iter := v.MapRange()
	if n == 1 {
		iter.Next()
		key, value := iter.Key(), iter.Value()
		w.writeSingleMapKey(key)
		w.writeReflect(value)
		return
	}
	plan := loadMapEncodePlan(v.Type())
	// SetIterKey/SetIterValue 避免为每条键值单独分配反射副本。
	var pairs reflect.Value
	if plan.reusable && n <= 16 {
		buffer := plan.borrowPairs(n)
		defer plan.releasePairs(buffer)
		pairs = buffer.pairs
	} else {
		pairs = reflect.MakeSlice(plan.pairs, n, n)
	}
	var small [16]mapOrderEntry
	var smallOrder [16]int
	entries := small[:0]
	order := smallOrder[:0]
	if n <= len(small) {
		entries = small[:n]
		order = smallOrder[:n]
	} else {
		buffer := borrowMapOrder(n)
		defer releaseMapOrder(buffer)
		entries = buffer.entries
		order = buffer.order
	}
	var keyWriter *Writer
	if plan.order == mapKeyBytes {
		keyWriter = new(Writer)
		keyWriter.options = w.options
		keyWriter.depth = w.depth
		keyWriter.elements = w.elements
		keyWriter.canonicalKey = true
		if limit := w.options.Limits.MaxBytes; limit != 0 {
			remaining := limit - uint64(len(w.buf))
			if remaining == 0 {
				w.encodeLimit("bytes", limit)
				return
			}
			keyWriter.options.Limits.MaxBytes = remaining
		}
	}
	// 快照阶段不调用业务 Codec；后续回调修改原 map 也不能截断已声明的条目。
	for i := 0; iter.Next(); i++ {
		pair := pairs.Index(i)
		key, value := pair.Field(0), pair.Field(1)
		key.SetIterKey(iter)
		value.SetIterValue(iter)
		order[i] = i
		// 标量键比较不调用业务方法，可以在复制期间完成；复合键留到完整快照之后编码。
		if plan.order == mapKeyString {
			entries[i].text = key.String()
			entries[i].number = uint64(len(entries[i].text))
		} else if plan.order == mapKeyNumber {
			number, valid := mapKeyNumberValue(key)
			if !valid {
				w.err = ErrNonCanonicalMapKey
				return
			}
			entries[i].number = number
		}
	}
	if plan.order == mapKeyBytes {
		for i := range n {
			key := pairs.Index(i).Field(0)
			entry := &entries[i]
			entry.start = len(keyWriter.buf)
			keyWriter.writeReflect(key)
			entry.end = len(keyWriter.buf)
			if keyWriter.err != nil {
				w.err = keyWriter.err
				return
			}
		}
	}
	var compare func(int, int) int
	switch plan.order {
	case mapKeyString:
		compare = func(a, b int) int {
			if c := cmp.Compare(entries[a].number, entries[b].number); c != 0 {
				return c
			}
			return strings.Compare(entries[a].text, entries[b].text)
		}
	case mapKeyNumber:
		compare = func(a, b int) int { return cmp.Compare(entries[a].number, entries[b].number) }
	case mapKeyBytes:
		w.elements = keyWriter.elements
		compare = func(a, b int) int {
			return bytes.Compare(keyWriter.buf[entries[a].start:entries[a].end], keyWriter.buf[entries[b].start:entries[b].end])
		}
	}
	// 只移动整数序号，不在快速排序中反复复制含字符串的完整比较记录。
	if n == 2 {
		if compare(0, 1) > 0 {
			order[0], order[1] = 1, 0
		}
	} else {
		slices.SortFunc(order, compare)
	}
	for i := 1; i < len(order); i++ {
		if compare(order[i-1], order[i]) == 0 {
			w.err = ErrNonCanonicalMapKey
			return
		}
	}
	for _, index := range order {
		entry := entries[index]
		pair := pairs.Index(index)
		if plan.order == mapKeyBytes {
			data := keyWriter.buf[entry.start:entry.end]
			w.ensure(len(data))
			if w.err != nil {
				return
			}
			w.buf = append(w.buf, data...)
		} else {
			w.writeMapKey(pair.Field(0))
		}
		w.writeReflect(pair.Field(1))
		if w.err != nil {
			return
		}
	}
}

func (w *Writer) writeMapKey(key reflect.Value) {
	previous := w.canonicalKey
	w.canonicalKey = true
	w.writeReflect(key)
	w.canonicalKey = previous
}

// 单元素路径可能遇到自定义键 Codec，panic 时也须恢复键编码上下文。
func (w *Writer) writeSingleMapKey(key reflect.Value) {
	previous := w.canonicalKey
	w.canonicalKey = true
	defer func() { w.canonicalKey = previous }()
	w.writeReflect(key)
}

// 数值 token 与本类型的大端编码字节顺序一致，有符号整数保留补码表示。
func mapKeyNumberValue(key reflect.Value) (uint64, bool) {
	switch key.Kind() {
	case reflect.Bool:
		if key.Bool() {
			return 1, true
		}
		return 0, true
	case reflect.Int8:
		return uint64(uint8(key.Int())), true
	case reflect.Int16:
		return uint64(uint16(key.Int())), true
	case reflect.Int32:
		return uint64(uint32(key.Int())), true
	case reflect.Int, reflect.Int64:
		return uint64(key.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return key.Uint(), true
	case reflect.Float32:
		value := float32(key.Float())
		if math.IsNaN(float64(value)) {
			return 0, false
		}
		if value == 0 {
			return 0, true
		}
		return uint64(math.Float32bits(value)), true
	case reflect.Float64:
		value := key.Float()
		if math.IsNaN(value) {
			return 0, false
		}
		if value == 0 {
			return 0, true
		}
		return math.Float64bits(value), true
	}
	return 0, false
}
