package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVirtualSharding_TCPStatePartitionAndSessionIsolation(t *testing.T) {
	n, members := newFailoverNetwork(t)
	declaration := vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}}, {Voters: []uint64{2}}}}
	directories := map[uint64]string{}
	start := func(id uint64, create bool) {
		if directories[id] == "" {
			directories[id] = t.TempDir()
		}
		declaration.NodeID, declaration.Path, declaration.Create = id, filepath.Join(directories[id], "shards"), create
		o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: filepath.Join(directories[id], "control.wal"), Create: create,
			HeartbeatInterval: 20 * time.Millisecond, ElectionMin: time.Second, ElectionMax: 2 * time.Second}
		n.systems[id] = publicVirtualSystem(t, n.backends[id], vivid.WithActorSystemRemoting(n.backends[id], members[id]), testCoordinationOption(o),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSharding(declaration), vivid.WithActorSystemClusterBootstrap(id == 1),
				vivid.WithActorSystemClusterSeeds(members[1]), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond)))
		n.refs[id] = n.systems[id].coordinationRef
		require.NoError(t, n.systems[id].clusterReady(3*time.Second).Wait())
	}
	for id := uint64(1); id <= 3; id++ {
		require.NoError(t, n.systems[id].Stop(3*time.Second))
	}
	for id := uint64(1); id <= 3; id++ {
		start(id, true)
	}
	n.leader(t, 1, 2, 3)
	declaration.NodeID, declaration.Path, declaration.Create = 0, "", false
	options := virtualClusterTestOptions{GroupID: "runtime", Members: members, Timeout: time.Second, HeartbeatInterval: 100 * time.Millisecond, FailureTimeout: 500 * time.Millisecond}
	provider := virtualActorTestFactory(func(string, string) vivid.Actor { return new(acceptanceLoadActor) })
	business := func(id uint64, host bool) *System {
		return newRemoteControlSystemAt(t, n, id, nil, func(s *System) {
			testVirtualRoutingOption(options)(s.options)
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSharding(declaration), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond))(s.options)
			s.options.RemotingCodec = acceptanceLoadCodec{}
			if host {
				s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", provider)}
			}
			s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
			s.cluster.storeError = s.cluster.initializeStore()
		})
	}
	host, standby, caller := business(4, true), business(5, true), business(6, false)
	waitPlacementMembers(t, caller, host.Ref().GetAddress(), standby.Ref().GetAddress())
	for _, s := range []*System{host, standby} {
		for shard, v := range s.virtualCoordinators() {
			// 控制组就绪不代表各数据片已当选；先确认本客户端的真实 TCP 多数派读取。
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				response, err := v.cluster.client.control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "shard-ready")
				if !assert.NoError(check, err, "host=%s shard=%d", s.Ref().GetAddress(), shard) {
					return
				}
				record := response.Record()
				assert.NoError(check, record.Err, "host=%s shard=%d record=%+v", s.Ref().GetAddress(), shard, record)
				assert.NotZero(check, record.Term)
				assert.NotZero(check, record.Index)
			}, 5*time.Second, 20*time.Millisecond)
			require.NoError(t, v.cluster.client.session.ensure(context.Background()))
		}
	}
	names := [2]string{}
	for i := 0; names[0] == "" || names[1] == ""; i++ {
		name := fmt.Sprintf("partition-%d", i)
		shard := logicalShard(2, "actor", "worker", name)
		names[shard] = name
	}
	request := func(name, message string) (acceptanceLoadReply, error) {
		var reply acceptanceLoadReply
		value, err := caller.Ask(caller.Cluster().VirtualRef("worker", name), message, 2*time.Second).Result()
		if err != nil {
			return reply, err
		}
		data, ok := value.([]byte)
		if !ok {
			return reply, fmt.Errorf("unexpected response %T", value)
		}
		err = json.Unmarshal(data, &reply)
		if err == nil && reply.Error != "" {
			err = fmt.Errorf("save failed: %s", reply.Error)
		}
		return reply, err
	}
	states := [2]acceptanceLoadState{}
	for i, name := range names {
		reply, err := request(name, "write:initial")
		require.NoError(t, err)
		states[i] = (acceptanceLoadState{}).next("initial")
		require.Equal(t, states[i], reply.State)
	}
	first, err := caller.lookupVirtualActorOwnership("worker", names[0]).Result()
	require.NoError(t, err)
	second, err := caller.lookupVirtualActorOwnership("worker", names[1]).Result()
	require.NoError(t, err)
	require.NotEqual(t, first.Group, second.Group, "分片历史必须显式区分")
	// 无法取得片零多数派时，片一仍可复核、执行及保存；不能回退到控制组。
	n.partition(1)
	_, err = request(names[0], "read")
	require.Error(t, err)
	reply, err := request(names[1], "write:other-shard")
	require.NoError(t, err)
	states[1] = states[1].next("other-shard")
	require.Equal(t, states[1], reply.State)
	n.partition()
	n.leader(t, 1, 2, 3)
	require.Eventually(t, func() bool { reply, err := request(names[0], "read"); return err == nil && reply.State == states[0] }, 6*time.Second, 20*time.Millisecond)
	// 原宿主失联后只发送读取探测，等待自动接管恢复原提交状态。
	before, err := caller.lookupVirtualActorOwnership("worker", names[0]).Result()
	require.NoError(t, err)
	oldHost, oldID := host, uint64(4)
	if before.OwnerAddress == standby.Ref().GetAddress() {
		oldHost, oldID = standby, 5
	}
	oldClient := oldHost.virtualCoordinatorFor("worker", names[0]).cluster.client
	otherClient := oldHost.virtualCoordinatorFor("worker", names[1]).cluster.client
	oldOtherOwner := otherClient.currentOwner()
	n.partition(oldID)
	require.Eventually(t, func() bool { reply, err := request(names[0], "read"); return err == nil && reply.State == states[0] }, 10*time.Second, 30*time.Millisecond)
	after, err := caller.lookupVirtualActorOwnership("worker", names[0]).Result()
	require.NoError(t, err)
	require.Equal(t, before.Group, after.Group)
	require.Greater(t, after.Generation, before.Generation)
	require.NotEqual(t, before.OwnerAddress, after.OwnerAddress)
	n.partition()
	n.leader(t, 1, 2, 3)
	require.Eventually(t, func() bool { return oldClient.currentOwner().InstanceID != before.OwnerInstanceID }, 6*time.Second, 10*time.Millisecond)
	require.Equal(t, oldOtherOwner, otherClient.currentOwner(), "未被接管的另一片会话不能被全局封禁或轮换")
	// 同片旧会话即使得知最新墓碑版本仍不能复活。
	session, exists, err := caller.virtualCoordinatorFor("worker", names[0]).cluster.client.readSession(context.Background(), clusterstore.VirtualOwner{Address: before.OwnerAddress, InstanceID: before.OwnerInstanceID})
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, session.Fenced)
	session.Fenced = false
	_, err = caller.virtualCoordinatorFor("worker", names[0]).cluster.client.writeSession(context.Background(), session)
	require.ErrorIs(t, err, clusterstore.ErrVirtualOwnershipConflict)
	// 将正确代次放到另一组不能访问或撤销原归属。
	wrong := after
	wrong.Group = second.Group
	require.ErrorIs(t, caller.revokeVirtualActorOwnership(wrong).Wait(), vivid.ErrorIllegalArgument)
	key := virtualKey{"worker", names[0]}
	bad := &virtual.ActivationRequest{Group: second.Group, Kind: key.kind, Name: key.name, Owner: otherClient.currentOwner().InstanceID, Timeout: time.Second}
	ref, err := NewRef(oldHost.Ref().GetAddress(), virtualDeliveryPath)
	require.NoError(t, err)
	value, err := caller.Ask(ref, bad, 2*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, virtual.ActivationInvalid, value.(*virtual.ActivationResult).Status)
	// 从原 WAL 重启片零，状态及历史标识不变，继续单次新写入。
	require.NoError(t, n.systems[1].Stop(3*time.Second))
	start(1, false)
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		client := caller.virtualCoordinatorFor("worker", names[0]).cluster.client
		ownership, exists, err := client.lookup(ctx, virtualKey{"worker", names[0]})
		return err == nil && exists && client.validate(ctx, ownership) == nil
	}, 5*time.Second, 20*time.Millisecond, "原 WAL 恢复后须先确认该片一致性读取与执行授权")
	reply, err = request(names[0], "write:after-restart")
	require.NoError(t, err)
	states[0] = states[0].next("after-restart")
	require.Equal(t, states[0], reply.State)
	for i, name := range names {
		reply, err = request(name, "read")
		require.NoError(t, err)
		require.Equal(t, states[i], reply.State)
	}
	require.NoError(t, host.drainVirtualActors(5*time.Second))
	require.NoError(t, standby.drainVirtualActors(5*time.Second))
}
