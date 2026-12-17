// 演示双节点可靠投递、有界 Actor 邮箱和显式业务确认。
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
)

type Task struct {
	ID    string
	Value int
}

func (*Task) Encode(w *vivid.Writer, m any) error {
	v := m.(*Task)
	return w.Write(v.ID, v.Value).Err()
}
func (*Task) Decode(r *vivid.Reader, m any) error { v := m.(*Task); return r.Read(&v.ID, &v.Value) }
func newSystem() (vivid.PrimaryActorSystem, string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	address := listener.Addr().String()
	if err = listener.Close(); err != nil {
		return nil, "", err
	}
	system := bootstrap.NewActorSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))), vivid.WithActorSystemRemoting(address), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("task", new(Task)) })))
	if err = system.Start(); err != nil {
		return nil, "", err
	}
	return system, address, nil
}
func main() {
	outbox := flag.String("outbox", "", "可选磁盘待发文件；恢复时接收地址必须保持不变")
	receiver := flag.String("receiver", "", "可选外部接收地址；省略时启动临时双节点演示")
	flag.Parse()
	if err := run(*outbox, *receiver); err != nil {
		panic(err)
	}
}
func run(outbox, address string) error {
	sender, _, err := newSystem()
	if err != nil {
		return err
	}
	defer sender.Stop(3 * time.Second)
	if address == "" {
		if outbox != "" {
			return fmt.Errorf("磁盘恢复示例需要 -receiver 指定稳定接收地址")
		}
		receiver, receiverAddress, err := newSystem()
		if err != nil {
			return err
		}
		defer receiver.Stop(3 * time.Second)
		ready := make(chan error, 1)
		_, err = receiver.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch event := ctx.Message().(type) {
			case *vivid.OnLaunch:
				_, err := ctx.System().Delivery().ConsumerActor("tasks", ctx, vivid.WithDeliveryConsumerCapacity(1))
				ready <- err
			case vivid.DeliveryEvent:
				task := event.Message().(*Task)
				// 生产业务应将身份去重与副作用放入同一持久事务，再 Confirm。
				fmt.Printf("processed %s: %d (sequence %d)\n", task.ID, task.Value, event.Sequence())
				if err := event.Confirm(); err != nil {
					ctx.Logger().Error(err.Error())
				}
			}
		}), vivid.WithActorMailboxCapacity(1))
		if err != nil {
			return err
		}
		if err = <-ready; err != nil {
			return err
		}
		address = receiverAddress
	}
	options := []vivid.DeliveryProducerOption{vivid.WithDeliveryProducerCapacity(8)}
	if outbox != "" {
		options = append(options, vivid.WithDeliveryOutbox(outbox))
	}
	producer, err := sender.Delivery().Producer(address, "tasks", options...)
	if err != nil {
		return err
	}
	defer producer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return vivid.StreamFromSlice([]*Task{{ID: "one", Value: 10}, {ID: "two", Value: 20}, {ID: "three", Value: 30}}).ToDelivery(ctx, producer)
}
