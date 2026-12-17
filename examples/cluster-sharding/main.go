// 在同一集群启动两个 Raft 业务分片，分别把投票多数放在声明的两个地域。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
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
	path := flag.String("path", "sharding-data", "本地演示数据目录")
	create := flag.Bool("create", false, "首次创建；恢复原目录时不指定")
	port := flag.Int("port", 9301, "四个连续本地监听端口的起始值")
	flag.Parse()
	if *port < 1 || *port > 65532 {
		return errors.New("port must be between 1 and 65532")
	}
	members := make(map[uint64]string, 4)
	for id := uint64(1); id <= 4; id++ {
		members[id] = fmt.Sprintf("127.0.0.1:%d", *port+int(id)-1)
	}
	declaration := vivid.ClusterShardingOptions{
		Shards: []vivid.ClusterShardOptions{
			{Voters: []uint64{1, 2, 3}, PrimaryDataCenter: "east", MinDataCenters: 2},
			{Voters: []uint64{1, 3, 4}, PrimaryDataCenter: "west", MinDataCenters: 2},
		},
		DataCenters: map[uint64]string{1: "east", 2: "east", 3: "west", 4: "west"},
	}
	var systems []vivid.ActorSystem
	defer func() {
		for i := len(systems) - 1; i >= 0; i-- {
			err = errors.Join(err, systems[i].Stop(5*time.Second))
		}
	}()
	for id := uint64(1); id <= 4; id++ {
		local := declaration
		local.NodeID, local.Path, local.Create = id, filepath.Join(*path, fmt.Sprint(id)), *create
		if err := os.MkdirAll(local.Path, 0700); err != nil {
			return err
		}
		system := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(members[id]), vivid.WithActorSystemClusterOptions(
			vivid.WithActorSystemClusterName("sharding-example"),
			vivid.WithActorSystemClusterCoordinationMembers(members),
			vivid.WithActorSystemClusterDataCenter(declaration.DataCenters[id]),
			vivid.WithActorSystemClusterSeeds(members[1]),
			vivid.WithActorSystemClusterBootstrap(id == 1),
			vivid.WithActorSystemClusterSharding(local),
		))
		if err := system.Start(); err != nil {
			return err
		}
		systems = append(systems, system)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store := systems[0].Cluster().Store("rooms")
	// 只读等待可用，不重发业务写入；Start 只确认本地监听及 WAL 初始化。
	for {
		if _, readErr := store.Get(ctx, "example"); readErr == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	record, err := store.Get(ctx, "example")
	if err != nil {
		return err
	}
	if !record.Exists {
		if _, err := store.Create(ctx, "example", []byte("shared across shard replicas")); err != nil {
			return err
		}
	}
	record, err = systems[3].Cluster().Store("rooms").Get(ctx, "example")
	if err != nil {
		return err
	}
	fmt.Printf("跨节点共享数据：%s，版本：%v\n", record.Value, record.Revision)
	for shard := uint32(0); shard < uint32(len(declaration.Shards)); shard++ {
		// 节点 1 属于两个分片，只读查询实际的本地副本状态。
		admin, err := clusteradmin.New(systems[0])
		if err != nil {
			return err
		}
		selected, err := admin.Shard(shard)
		if err != nil {
			return err
		}
		status, err := selected.Status(time.Second).Result()
		if err != nil {
			return err
		}
		fmt.Printf("分片 %d：本地节点 %d，Leader 线索 %d，主地域 %s\n", shard, status.NodeID, status.Leader, declaration.Shards[shard].PrimaryDataCenter)
	}
	return nil
}
