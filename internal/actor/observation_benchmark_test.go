package actor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
)

// 投递基准与既有 BenchmarkContext_Tell 保持相同计时范围；不表示端到端延迟。
func BenchmarkObservationTell(b *testing.B) {
	for _, mode := range []observability.Mode{observability.Off, observability.Metrics, observability.Diagnostics, observability.Trace} {
		rates := []float64{0}
		if mode == observability.Trace {
			rates = []float64{.01, .1, 1}
		}
		for _, rate := range rates {
			b.Run(fmt.Sprintf("mode%d/rate%.2f", mode, rate), func(b *testing.B) {
				observer, err := observability.New(observability.Options{Mode: mode, SampleRate: rate})
				if err != nil {
					b.Fatal(err)
				}
				system := NewSystem(vivid.WithActorSystemObserver(observer), vivid.WithActorSystemLogger(log.NewSilentLogger()))
				if err = system.Start(); err != nil {
					b.Fatal(err)
				}
				defer func() {
					if err := system.Stop(); err != nil {
						b.Fatal(err)
					}
					_ = observer.Close(context.Background())
				}()
				ref, err := system.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}))
				if err != nil {
					b.Fatal(err)
				}
				message := struct{}{}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					system.Tell(ref, message)
				}
				b.StopTimer()
			})
		}
	}
}

// Ask 每次等待真实应答，不通过积压或空操作代替请求往返。
func BenchmarkObservationAsk(b *testing.B) {
	for _, mode := range []observability.Mode{observability.Off, observability.Metrics, observability.Diagnostics, observability.Trace} {
		rates := []float64{0}
		if mode == observability.Trace {
			rates = []float64{.01, .1, 1}
		}
		for _, rate := range rates {
			b.Run(fmt.Sprintf("mode%d/rate%.2f", mode, rate), func(b *testing.B) {
				observer, err := observability.New(observability.Options{Mode: mode, SampleRate: rate})
				if err != nil {
					b.Fatal(err)
				}
				system := NewSystem(vivid.WithActorSystemObserver(observer), vivid.WithActorSystemLogger(log.NewSilentLogger()))
				if err = system.Start(); err != nil {
					b.Fatal(err)
				}
				defer func() {
					if err := system.Stop(); err != nil {
						b.Fatal(err)
					}
					_ = observer.Close(context.Background())
				}()
				ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
					if _, ok := ctx.Message().(int); ok {
						ctx.Reply(1)
					}
				}))
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := system.Ask(ref, 1, time.Second).Result(); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
			})
		}
	}
}
