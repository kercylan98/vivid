package actor

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
)

// BenchmarkRouterAskRoundTrip 等待真实 Worker 回复，包含 Router 选择、两次邮箱调度和调用方 Future。
func BenchmarkRouterAskRoundTrip(b *testing.B) {
	for _, mode := range []string{"direct", "round-robin", "consistent-hash", "service"} {
		b.Run(mode, func(b *testing.B) {
			s := NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()))
			if err := s.Start(); err != nil {
				b.Fatal(err)
			}
			defer s.Stop(time.Second)
			var refs vivid.ActorRefs
			for range 4 {
				ref, err := s.ActorOf(routerWorker(), vivid.WithActorService("benchmark"))
				if err != nil {
					b.Fatal(err)
				}
				refs = append(refs, ref)
			}
			target := refs[0]
			var err error
			switch mode {
			case "round-robin":
				target, err = s.RouterOf(vivid.NewRouterGroup(refs))
			case "consistent-hash":
				target, err = s.RouterOf(vivid.NewRouterGroup(refs, vivid.WithRouterConsistentHash(func(vivid.Message) (string, error) { return "same-key", nil })))
			case "service":
				target, err = s.RouterOf(vivid.NewServiceRouter("benchmark"))
				if err == nil {
					deadline := time.Now().Add(time.Second)
					for {
						value, e := s.Ask(target, &vivid.RouterSnapshotRequest{}, time.Second).Result()
						if e != nil {
							b.Fatal(e)
						}
						if len(value.(*vivid.RouterSnapshot).Routees) == 4 {
							break
						}
						if time.Now().After(deadline) {
							b.Fatal("service discovery not ready")
						}
						time.Sleep(time.Millisecond)
					}
				}
			}
			if err != nil {
				b.Fatal(err)
			}
			if err = s.Ask(target, 1, time.Second).Wait(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err = s.Ask(target, 1, time.Second).Wait(); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})
	}
}
