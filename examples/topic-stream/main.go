// 演示 Topic 发布、独立订阅和有背压的 Actor Sink。
package main

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
)

type Order struct {
	ID     string
	Amount int
}

func (*Order) Encode(w *vivid.Writer, m any) error {
	p := m.(*Order)
	return w.Write(p.ID, p.Amount).Err()
}
func (*Order) Decode(r *vivid.Reader, m any) error { p := m.(*Order); return r.Read(&p.ID, &p.Amount) }

func main() {
	if err := run(); err != nil {
		panic(err)
	}
}
func run() error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	address := listener.Addr().String()
	if err = listener.Close(); err != nil {
		return err
	}
	system := bootstrap.NewActorSystem(
		vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))),
		vivid.WithActorSystemRemoting(address),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("orders-demo"), vivid.WithActorSystemClusterLaunchDelay(0)),
		vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) { registry.RegisterMessage("order", new(Order)) })),
	)
	if err = system.Start(); err != nil {
		return err
	}
	defer system.Stop(3 * time.Second)
	consumer, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if order, ok := ctx.Message().(*Order); ok {
			fmt.Printf("processed %s: %d\n", order.ID, order.Amount)
			ctx.Reply(true)
		}
	}))
	if err != nil {
		return err
	}
	topic := system.Cluster().Topic("orders")
	subscription, err := topic.Subscribe(vivid.WithTopicSubscriptionCapacity(8))
	if err != nil {
		return err
	}
	defer subscription.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	flow := vivid.StreamFromTopic[*Order](subscription).Take(3).Map(func(_ context.Context, order *Order) (*Order, error) { order.Amount *= 2; return order, nil })
	go func() { done <- flow.ToActor(ctx, system, consumer) }()
	// 实际业务应以业务 ID 核对未知结果，不能因超时直接重发。
	for _, order := range []*Order{{ID: "one", Amount: 10}, {ID: "two", Amount: 20}, {ID: "three", Amount: 30}} {
		result, err := topic.Publish(ctx, order)
		if err != nil {
			return fmt.Errorf("publish %s (%v): %w", order.ID, result.Nodes, err)
		}
	}
	return <-done
}
