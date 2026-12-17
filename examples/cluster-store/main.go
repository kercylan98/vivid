package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	path := flag.String("path", "store.wal", "协调节点 WAL 路径，父目录须存在")
	create := flag.Bool("create", false, "首次创建；恢复已有文件时不指定")
	ownerAddress := flag.String("owner", "127.0.0.1:9201", "单成员协调节点地址")
	clientAddress := flag.String("client", "127.0.0.1:9202", "业务节点地址")
	flag.Parse()
	members := map[uint64]string{1: *ownerAddress}
	owner := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(*ownerAddress), vivid.WithActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("store-example"),
		vivid.WithActorSystemClusterCoordinationMembers(members),
		vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 1, Path: *path, Create: *create})))
	if err = owner.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Stop(5*time.Second)) }()
	// 演示进程负责启动唯一协调节点，在接收业务前等待其首次选主；不重试业务写入。
	admin, err := clusteradmin.New(owner)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		status, statusErr := admin.Status(time.Second).Result()
		if statusErr != nil {
			return statusErr
		}
		if status.Role == vivid.CoordinationLeader {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	client := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(*clientAddress), vivid.WithActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("store-example"), vivid.WithActorSystemClusterCoordinationMembers(members)))
	if err = client.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Stop(5*time.Second)) }()
	store := client.Cluster().Store("rooms")
	record, err := store.Get(ctx, "1001")
	if err != nil {
		return err
	}
	if record.Exists {
		fmt.Printf("恢复已保存的数据：%s，版本：%s\n", record.Value, record.Revision)
		return nil
	}
	revision, err := store.Create(ctx, "1001", []byte("waiting"))
	if err != nil {
		return err
	}
	_, err = owner.Cluster().Store("rooms").CompareAndSwap(ctx, "1001", revision, []byte("started"))
	if err != nil {
		return err
	}
	record, err = store.Get(ctx, "1001")
	if err == nil {
		fmt.Printf("跨节点读取：%s，版本：%s\n", record.Value, record.Revision)
	}
	return err
}
