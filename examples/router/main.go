package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
)

type Job struct {
	Key   string
	Value int
}
type Result struct {
	Worker string
	Value  int
}
type worker struct{}

func (*worker) OnReceive(ctx vivid.ActorContext) {
	if job, ok := ctx.Message().(Job); ok {
		ctx.Reply(Result{Worker: ctx.Ref().String(), Value: job.Value * 2})
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() (err error) {
	system := bootstrap.NewActorSystem()
	if err = system.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, system.Stop()) }()
	pool, err := system.RouterOf(vivid.NewRouterPool(3, vivid.ActorProviderFN(func() vivid.Actor { return new(worker) })), vivid.WithActorName("compute-pool"))
	if err != nil {
		return err
	}
	for i := range 3 {
		result, err := system.Ask(pool, Job{Key: "customer-42", Value: i}).Result()
		if err != nil {
			return err
		}
		fmt.Printf("pool: %+v\n", result)
	}
	for i := range 2 {
		if _, err = system.ActorOf(new(worker), vivid.WithActorName(fmt.Sprintf("service-%d", i)), vivid.WithActorService("compute")); err != nil {
			return err
		}
	}
	listing, err := system.Services().Lookup(context.Background(), "compute")
	if err != nil {
		return err
	}
	fmt.Printf("services: %d, complete: %t\n", len(listing.Endpoints), listing.Complete)
	group, err := system.RouterOf(vivid.NewServiceRouter("compute", vivid.WithRouterConsistentHash(func(message vivid.Message) (string, error) {
		job, ok := message.(Job)
		if !ok {
			return "", vivid.ErrorIllegalArgument
		}
		return job.Key, nil
	})))
	if err != nil {
		return err
	}
	// 新建服务 Group 尚未完成首次发现；只查询就绪情况，不重发业务写入。
	deadline := time.Now().Add(3 * time.Second)
	for {
		value, err := system.Ask(group, &vivid.RouterSnapshotRequest{}, time.Second).Result()
		if err != nil {
			return err
		}
		if len(value.(*vivid.RouterSnapshot).Routees) > 0 {
			break
		}
		if time.Now().After(deadline) {
			return vivid.ErrorRouterNoRoutees
		}
		time.Sleep(10 * time.Millisecond)
	}
	result, err := system.Ask(group, Job{Key: "customer-42", Value: 21}).Result()
	if err != nil {
		return err
	}
	fmt.Printf("service: %+v\n", result)
	return nil
}
