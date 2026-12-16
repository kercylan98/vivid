package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
)

type counterMessage struct {
	Delta      int
	Total      int
	Generation uint64
}

func (*counterMessage) Encode(w *vivid.Writer, message any) error {
	m := message.(*counterMessage)
	return w.Write(m.Delta, m.Total, m.Generation).Err()
}

func (*counterMessage) Decode(r *vivid.Reader, message any) error {
	m := message.(*counterMessage)
	return r.Read(&m.Delta, &m.Total, &m.Generation)
}

type counter struct {
	total int
	save  vivid.VirtualStateSaver
}

func (c *counter) OnRestoreVirtualState(data []byte, save vivid.VirtualStateSaver) error {
	if data != nil {
		if len(data) != 8 {
			return errors.New("invalid counter state")
		}
		c.total = int(binary.LittleEndian.Uint64(data))
	}
	c.save = save
	return nil
}

func (c *counter) OnReceive(ctx vivid.ActorContext) {
	message, ok := ctx.Message().(*counterMessage)
	if !ok {
		return
	}
	total := c.total + message.Delta
	if err := c.save(binary.LittleEndian.AppendUint64(nil, uint64(total))); err != nil {
		ctx.Reply(err)
		return
	}
	c.total = total
	activation, _ := ctx.VirtualActivation()
	ctx.Reply(&counterMessage{Total: total, Generation: activation.Generation})
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	ownerAddress := flag.String("owner", "127.0.0.1:9101", "业务与单成员协调节点的广告地址")
	clientAddress := flag.String("client", "127.0.0.1:9102", "发送节点的广告地址")
	path := flag.String("path", "node.wal", "协调节点 WAL 路径，父目录须已存在")
	create := flag.Bool("create", false, "首次创建；恢复已有文件时不指定")
	flag.Parse()
	register := vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
		registry.RegisterMessage("counter", new(counterMessage))
	}))
	members := map[uint64]string{1: *ownerAddress}
	owner := bootstrap.NewActorSystem(register, vivid.WithActorSystemRemoting(*ownerAddress),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("example"),
			vivid.WithActorSystemClusterCoordinationMembers(members),
			vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 1, Path: *path, Create: *create}),
			vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{})),
		vivid.WithActorSystemVirtualActorProvider("counter", vivid.VirtualActorProviderFN(func(kind, name string) vivid.Actor {
			return new(counter)
		})))
	if err = owner.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Stop(5*time.Second)) }()
	// 本例只有一个投票成员，等待本地成为 Leader 后再进行首次业务调用。
	ticker, deadline := time.NewTicker(20*time.Millisecond), time.NewTimer(5*time.Second)
	defer ticker.Stop()
	defer deadline.Stop()
	admin, adminErr := clusteradmin.New(owner)
	if adminErr != nil {
		return adminErr
	}
	for {
		status, statusErr := admin.Status(time.Second).Result()
		if statusErr != nil {
			return statusErr
		}
		if status.Role == vivid.CoordinationLeader {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return fmt.Errorf("等待单成员协调节点选主超时")
		}
	}
	client := bootstrap.NewActorSystem(register, vivid.WithActorSystemRemoting(*clientAddress),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("example"),
			vivid.WithActorSystemClusterCoordinationMembers(members),
			vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{})))
	if err = client.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Stop(5*time.Second)) }()
	// 首次选址使用本地成员视图，先等待加入包含业务节点的集群。
	if err = client.Cluster().Ready(5 * time.Second).Wait(); err != nil {
		return err
	}
	result, err := client.Ask(client.Cluster().VirtualRef("counter", "one"), &counterMessage{Delta: 2}, 5*time.Second).Result()
	if err != nil {
		return err
	}
	if failure, ok := result.(error); ok {
		return failure
	}
	reply, ok := result.(*counterMessage)
	if !ok || reply == nil {
		return fmt.Errorf("计数器返回异常消息：%T", result)
	}
	fmt.Printf("counter/one: %d (generation=%d)\n", reply.Total, reply.Generation)
	clientAdmin, err := clusteradmin.New(client)
	if err != nil {
		return err
	}
	ownership, err := clientAdmin.LookupOwnership("counter", "one").Result()
	if err != nil {
		return err
	}
	fmt.Printf("ownership: exists=%t address=%s generation=%d\n", ownership.Exists, ownership.OwnerAddress, ownership.Generation)
	if err := admin.DrainVirtualActors(5 * time.Second); err != nil {
		return err
	}
	ownership, err = clientAdmin.LookupOwnership("counter", "one").Result()
	if err != nil {
		return err
	}
	fmt.Printf("drained: ownership exists=%t\n", ownership.Exists)
	return nil
}
