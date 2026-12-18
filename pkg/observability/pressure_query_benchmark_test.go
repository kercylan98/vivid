package observability

import (
	"fmt"
	"testing"
	"time"
)

// 真实 4096 来源目录；分别验证稳定分页和每次身份变更后的首个分页成本。
// 每次查询保持相同过滤器、返回条数和扫描预算，不以减少来源制造收益。
func BenchmarkPressureQuery(b *testing.B) {
	for _, limit := range []int{1, 128, 256} {
		b.Run(fmt.Sprintf("page%d", limit), func(b *testing.B) {
			for _, change := range []bool{false, true} {
				name := "stable"
				if change {
					name = "directory-change"
				}
				b.Run(name, func(b *testing.B) {
					o, err := New(Options{Mode: Diagnostics, TTL: time.Hour})
					if err != nil {
						b.Fatal(err)
					}
					for i := range 4096 {
						o.UpdatePressure(PressureSnapshot{Component: PressureStoreQueue, InstanceID: fmt.Sprintf("store-%04d", i), ItemsKnown: true})
					}
					q := PressureQuery{After: string(PressureStoreQueue) + "\x00store-2047", Limit: limit, ScanLimit: limit}
					o.FindPressures(q)
					row := PressureSnapshot{Component: PressureStoreQueue, InstanceID: "store-0000", ItemsKnown: true}
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if change {
							o.RemovePressure(row.Component, row.InstanceID)
						}
						// 目录身份稳定时，压力值仍持续改变，查询必须读取本次发布的值。
						row.PendingItems = int64(i)
						o.UpdatePressure(row)
						page := o.FindPressures(q)
						if len(page.Pressures) != limit || page.Pressures[0].InstanceID != "store-2048" || !page.Truncated {
							b.Fatal("pagination changed")
						}
					}
				})
			}
		})
	}
}
