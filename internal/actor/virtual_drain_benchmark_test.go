package actor

import (
	"strconv"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
)

// BenchmarkVirtualDrain100 只计时100个已激活本地虚拟 Actor 的完整排空，不包含初始化和系统停止。
// 无邮箱积压、协调存储及远程通信，不代表集群归属释放或业务收尾的成本。
func BenchmarkVirtualDrain100(b *testing.B) {
	b.ReportAllocs()
	b.StopTimer()
	for range b.N {
		s := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}), vivid.WithActorSystemVirtualActorProvider("worker",
			vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return vivid.ActorFN(virtualReply) })))
		if err := s.Start(); err != nil {
			b.Fatal(err)
		}
		for i := range 100 {
			if err := s.Ask(s.Cluster().VirtualRef("worker", strconv.Itoa(i)), 1).Wait(); err != nil {
				_ = s.Stop(5 * time.Second)
				b.Fatal(err)
			}
		}
		b.StartTimer()
		err := s.drainVirtualActors(5 * time.Second)
		b.StopTimer()
		stopErr := s.Stop(5 * time.Second)
		if err != nil || stopErr != nil {
			b.Fatalf("虚拟 Actor 排空失败: %v, 系统停止失败: %v", err, stopErr)
		}
	}
}
