// 演示非阻塞请求、可取消业务任务及一次性延迟回复。
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
)

type query struct{ ID int }

func main() {
	if err := run(); err != nil {
		panic(err)
	}
}
func run() error {
	system := bootstrap.NewActorSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))))
	if err := system.Start(); err != nil {
		return err
	}
	defer system.Stop(3 * time.Second)
	backend, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		request, ok := ctx.Message().(query)
		if !ok {
			return
		}
		// 仅传入本次请求的值；任务协程不能访问 ctx 或 Actor 状态。
		_, err := ctx.Async().Task(time.Second, func(taskCtx context.Context) (vivid.Message, error) {
			timer := time.NewTimer(10 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-taskCtx.Done():
				return nil, taskCtx.Err()
			case <-timer.C:
				return fmt.Sprintf("order-%d ready", request.ID), nil
			}
		}, func(ctx vivid.ActorContext, result vivid.AsyncResult) {
			// 续接回到邮箱，Sender 仍是发起这次任务时的请求方。
			if result.Error != nil {
				ctx.Reply(result.Error)
			} else {
				ctx.Reply(result.Message)
			}
		})
		if err != nil {
			ctx.Reply(err)
		}
	}), vivid.WithActorAsyncCapacity(8), vivid.WithActorMailboxCapacity(16))
	if err != nil {
		return err
	}
	service, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		request, ok := ctx.Message().(query)
		if !ok {
			return
		}
		reply, err := ctx.Async().DeferReply(2 * time.Second)
		if err != nil {
			ctx.Reply(err)
			return
		}
		_, err = ctx.Async().Request(backend, request, func(ctx vivid.ActorContext, result vivid.AsyncResult) {
			// reply 已捕获原请求者；同一句柄只能完成一次，也可交给外部协程回复。
			if result.Error != nil {
				_ = reply.Reply(result.Error)
			} else {
				_ = reply.Reply(result.Message)
			}
		}, time.Second)
		if err != nil {
			_ = reply.Reply(err)
		}
	}), vivid.WithActorAsyncCapacity(8), vivid.WithActorAsyncReentrancy(true))
	if err != nil {
		return err
	}
	futures := make([]vivid.Future[vivid.Message], 3)
	for i := range futures {
		futures[i] = system.Ask(service, query{ID: i + 1}, 3*time.Second)
	}
	for _, future := range futures {
		result, err := future.Result()
		if err != nil {
			return err
		}
		fmt.Println(result)
	}
	return nil
}
