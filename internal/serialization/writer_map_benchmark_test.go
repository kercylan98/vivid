package serialization

import (
	"fmt"
	"strconv"
	"testing"
)

type mapBenchmarkKey struct {
	Tenant string
	ID     uint64
}

type mapBenchmarkValue struct {
	ID   uint64
	Name string
}

var mapBenchmarkOutput []byte

func BenchmarkWriterMap(b *testing.B) {
	for _, test := range []struct {
		name string
		make func(int) any
	}{
		{"StringInt", func(n int) any {
			m := make(map[string]uint64, n)
			for i := range n {
				m[fmt.Sprintf("key-%08d", n-i)] = uint64(i)
			}
			return m
		}},
		{"IntStruct", func(n int) any {
			m := make(map[int64]mapBenchmarkValue, n)
			for i := range n {
				m[int64(i-n/2)] = mapBenchmarkValue{ID: uint64(i), Name: "payload"}
			}
			return m
		}},
		{"StructInt", func(n int) any {
			m := make(map[mapBenchmarkKey]uint64, n)
			for i := range n {
				m[mapBenchmarkKey{Tenant: "tenant", ID: uint64(n - i)}] = uint64(i)
			}
			return m
		}},
		{"Nested", func(n int) any {
			m := make(map[string]map[string]uint64, n)
			for i := range n {
				m[strconv.Itoa(i)] = map[string]uint64{"b": 2, "a": 1}
			}
			return m
		}},
	} {
		for _, size := range []int{0, 1, 8, 64, 1024} {
			value := test.make(size)
			b.Run(fmt.Sprintf("%s/N%d/Unordered", test.name, size), func(b *testing.B) {
				benchmarkWriterMap(b, value)
			})
			b.Run(fmt.Sprintf("%s/N%d/Deterministic", test.name, size), func(b *testing.B) {
				benchmarkWriterMap(b, value, WriterOptions{Deterministic: true})
			})
		}
	}
}

func benchmarkWriterMap(b *testing.B, value any, options ...WriterOptions) {
	warm := GetWriter(options...)
	warm.Write(value)
	if warm.Err() != nil {
		b.Fatal(warm.Err())
	}
	b.SetBytes(int64(len(warm.Bytes())))
	PutWriter(warm)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		w := GetWriter(options...)
		w.Write(value)
		if w.Err() != nil {
			b.Fatal(w.Err())
		}
		mapBenchmarkOutput = w.Bytes()
		PutWriter(w)
	}
}
