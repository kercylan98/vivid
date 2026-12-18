// 演示无需网关、Console 或外部 Collector 的内核观测。
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = observer.Close(ctx)
	}()
	system := bootstrap.NewActorSystem(vivid.WithActorSystemObserver(observer),
		vivid.WithActorSystemLogger(log.NewSilentLogger()))
	if err := system.Start(); err != nil {
		return err
	}
	defer system.Stop(3 * time.Second)
	worker, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(string); ok {
			ctx.Reply(message)
		}
	}), vivid.WithActorName("observed-worker"), vivid.WithActorMailboxCapacity(8))
	if err != nil {
		return err
	}
	if _, err = system.Ask(worker, "hello", time.Second).Result(); err != nil {
		return err
	}
	// 查询返回的是独立值快照，不向目标 Actor 发消息。
	page := observer.ReadEvents(observability.Query{ActorPath: worker.GetPath(), Limit: 16})
	fmt.Printf("observation=%s events=%d dropped=%d\n", page.Availability, len(page.Events), page.Coverage.Dropped)
	return observer.WriteJSON(os.Stdout)
}
