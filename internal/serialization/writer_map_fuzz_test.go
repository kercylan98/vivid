package serialization

import (
	"bytes"
	"reflect"
	"testing"
)

func FuzzWriterDeterministicMap(f *testing.F) {
	f.Add([]byte("tenant-a:1;tenant-b:2;tenant-c:3"))
	f.Add([]byte{0, 1, 2, 3, 255, 0, 255, 7, 8, 9})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1024 {
			data = data[:1024]
		}
		type entry struct {
			key   string
			value uint64
		}
		entries := make([]entry, 0, 128)
		first := make(map[string]uint64)
		for i := 0; i < len(data) && len(entries) < 128; {
			size := min(1+int(data[i])%8, len(data)-i)
			key := string(data[i : i+size])
			if _, exists := first[key]; !exists {
				value := uint64(i)
				first[key] = value
				entries = append(entries, entry{key, value})
			}
			i += size
		}
		second := make(map[string]uint64, len(entries))
		for i := len(entries) - 1; i >= 0; i-- {
			second[entries[i].key] = entries[i].value
		}
		encode := func(value any) []byte {
			w := NewWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxBytes: 16384, MaxElements: 256, MaxDepth: 8}})
			w.Write(value)
			if w.Err() != nil {
				t.Fatal(w.Err())
			}
			return w.Bytes()
		}
		encoded := encode(first)
		if !bytes.Equal(encoded, encode(second)) || !bytes.Equal(encoded, encode(first)) {
			t.Fatal("相同条目必须生成相同规范字节")
		}
		var decoded map[string]uint64
		if err := NewReader(encoded).Read(&decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, decoded) {
			t.Fatal("确定性路径必须保留全部条目")
		}
	})
}
