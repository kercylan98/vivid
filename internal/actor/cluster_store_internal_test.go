package actor

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func storeTestOptions(group string, members map[uint64]string) vivid.ActorSystemOption {
	return vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName(group),
		vivid.WithActorSystemClusterCoordinationMembers(members), vivid.WithActorSystemClusterLaunchDelay(0),
		vivid.WithActorSystemClusterGossipInterval(10*time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(300*time.Millisecond))
}

func TestClusterStore_PublicTCPAndRecovery(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	owner := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), storeTestOptions(o.GroupID, o.Members))
	require.False(t, caller.virtualCoordinator.cluster.client.session.started.Load(), "仅使用业务存储不启动虚拟宿主续约")
	require.False(t, caller.virtualCoordinator.cluster.balancing, "仅使用业务存储不启动虚拟 Actor 再平衡")
	a, b := owner.Cluster().Store("rooms"), caller.Cluster().Store("rooms")
	ctx := context.Background()
	missing, err := b.Get(ctx, "one")
	require.NoError(t, err)
	require.Equal(t, vivid.ClusterStoreRecord{}, missing)
	data := []byte("first")
	revision, err := a.Create(ctx, "one", data)
	require.NoError(t, err)
	clear(data)
	record, err := b.Get(ctx, "one")
	require.NoError(t, err)
	require.Equal(t, "first", string(record.Value))
	require.Equal(t, revision, record.Revision)
	clear(record.Value)
	_, err = b.Create(ctx, "one", nil)
	require.ErrorIs(t, err, vivid.ErrorClusterStoreConflict)
	// 两个系统同时使用相同版本，仅一个更新能成功。
	var wait sync.WaitGroup
	var successes, conflicts atomic.Int32
	for i := range 12 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			store := a
			if i%2 == 0 {
				store = b
			}
			_, err := store.CompareAndSwap(ctx, "one", revision, []byte("updated"))
			if err == nil {
				successes.Add(1)
			} else if vivid.ErrorClusterStoreConflict.Is(err) {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected CAS error: %v", err)
			}
		}()
	}
	wait.Wait()
	require.EqualValues(t, 1, successes.Load())
	require.EqualValues(t, 11, conflicts.Load())
	require.ErrorIs(t, b.Delete(ctx, "one", revision), vivid.ErrorClusterStoreConflict)
	other := caller.Cluster().Store("other")
	_, err = other.Create(ctx, "one", nil)
	require.NoError(t, err)
	empty, err := other.Get(ctx, "one")
	require.NoError(t, err)
	require.True(t, empty.Exists, "空值与不存在区分")
	large := make([]byte, 1<<20)
	large[0], large[len(large)-1] = 1, 2
	_, err = b.Create(ctx, "large", large)
	require.NoError(t, err)
	largeRecord, err := a.Get(ctx, "large")
	require.NoError(t, err)
	require.Equal(t, large, largeRecord.Value, "完整大值经过 TCP 与编解码")
	record, err = b.Get(ctx, "one")
	require.NoError(t, err)
	require.Equal(t, "updated", string(record.Value))
	compacted, err := owner.Ask(owner.coordinationRef, clusterstore.RaftRuntimeCompact{}, 3*time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, compacted.(clusterstore.RaftRuntimeResult).Err)
	// 使用原 WAL 恢复节点，长期保存的调用方句柄仍访问同一数据。
	require.NoError(t, owner.Stop(3*time.Second))
	o.Create = false
	recovered := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, recovered)
	after, err := b.Get(ctx, "one")
	require.NoError(t, err)
	require.Equal(t, record, after)
	require.NoError(t, b.Delete(ctx, "one", record.Revision))
	next, err := b.Create(ctx, "one", []byte("new"))
	require.NoError(t, err)
	require.Equal(t, next.Group, record.Revision.Group)
	require.Greater(t, next.Index, record.Revision.Index)
	require.ErrorIs(t, b.Delete(ctx, "one", record.Revision), vivid.ErrorClusterStoreConflict)
	require.False(t, caller.virtualCoordinator.cluster.client.session.started.Load(), "存储读写及原 WAL 恢复不激活虚拟宿主会话")
}

func TestClusterStore_TCPStateCapacity(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	owner := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), storeTestOptions(o.GroupID, o.Members))
	store := caller.Cluster().Store("app")
	for i := range 15 {
		_, err := store.Create(context.Background(), string(rune('a'+i)), make([]byte, 1<<20))
		require.NoError(t, err)
	}
	_, err := store.Create(context.Background(), "overflow", make([]byte, 1<<20))
	require.ErrorIs(t, err, vivid.ErrorClusterStoreCapacity)
	// 业务满额后仍能提交内部协调记录，错误不能使共识节点进入失败状态。
	response, err := owner.Ask(owner.coordinationRef, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: "capacity-control", Value: []byte("ok")}}, 3*time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, response.(clusterstore.RaftRuntimeExecution).Err)
	require.True(t, response.(clusterstore.RaftRuntimeExecution).Result.Applied)
	record, err := store.Get(context.Background(), "a")
	require.NoError(t, err)
	require.NoError(t, store.Delete(context.Background(), "a", record.Revision))
	_, err = store.Create(context.Background(), "overflow", make([]byte, 1<<20))
	require.NoError(t, err)
}

func BenchmarkClusterStore_TCPGet(b *testing.B) {
	addresses := make([]string, 2)
	for i := range addresses {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(b, err)
		addresses[i] = listener.Addr().String()
		require.NoError(b, listener.Close())
	}
	address := addresses[0]
	o := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), address)
	owner := publicVirtualSystem(b, address, testCoordinationOption(o))
	waitCoordinationLeader(b, owner)
	caller := publicVirtualSystem(b, addresses[1], storeTestOptions(o.GroupID, o.Members))
	store := caller.Cluster().Store("app")
	_, err := store.Create(context.Background(), "one", make([]byte, 64))
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := store.Get(context.Background(), "one"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestClusterStore_ArgumentsLifecycleAndAdmission(t *testing.T) {
	system := NewSystem()
	store := system.Cluster().Store("app")
	_, err := store.Get(context.Background(), "key")
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, system.Start())
	_, err = store.Get(context.Background(), "key")
	require.ErrorIs(t, err, vivid.ErrorClusterStoreNotEnabled)
	_, err = store.Get(nil, "key")
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	for _, pair := range [][2]string{{"", "key"}, {"app", ""}, {strings.Repeat("a", 129), "key"}, {"app", strings.Repeat("k", 769)}, {"\xff", "key"}} {
		_, err = system.Cluster().Store(pair[0]).Get(context.Background(), pair[1])
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	_, err = store.CompareAndSwap(context.Background(), "key", vivid.ClusterStoreRevision{}, nil)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	require.ErrorIs(t, store.Delete(context.Background(), "key", vivid.ClusterStoreRevision{}), vivid.ErrorIllegalArgument)
	_, err = store.Create(context.Background(), "key", make([]byte, (1<<20)+1))
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.Create(ctx, "key", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, system.Stop(time.Second))
	_, err = store.Get(context.Background(), "key")
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)

	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	owner := publicVirtualSystem(t, address, testCoordinationOption(o))
	for range cap(owner.cluster.storeSlots) {
		owner.cluster.storeSlots <- struct{}{}
	}
	_, err = owner.Cluster().Store("app").Create(context.Background(), "key", nil)
	require.ErrorIs(t, err, vivid.ErrorClusterStoreOverloaded)
	for range cap(owner.cluster.storeSlots) {
		<-owner.cluster.storeSlots
	}
}

// attachRuntimeStore 仅供测试将公开存储入口接入故障代理的 /raft 节点，不增加生产配置入口。
func attachRuntimeStore(t *testing.T, s *System, n *raftRuntimeNetwork) {
	t.Helper()
	config := n.config
	config.NodeID = config.Voters[0]
	control, err := newRaftControlClient(s, config, n.refs)
	require.NoError(t, err)
	s.cluster.storeControl, s.cluster.storeSlots = control, make(chan struct{}, 64)
}

func TestClusterStore_TCPLostReplyNeverRetries(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	replies := make(chan probeRequest, 2)
	var held atomic.Bool
	var writes atomic.Int32
	system := newRemoteControlSystem(t, n, func(request probeRequest) bool {
		if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && response.Operation == clusterstore.RaftControlExecute {
			writes.Add(1)
			if held.CompareAndSwap(false, true) {
				replies <- request
				return true
			}
		}
		return false
	}, func(s *System) { attachRuntimeStore(t, s, n) })
	store := system.Cluster().Store("app")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := store.Create(ctx, "one", []byte("committed"))
		result <- err
	}()
	late := receiveRetryResult(t, replies)
	require.True(t, late.message.(*clusterstore.RaftControlResponse).Applied)
	cancel()
	require.ErrorIs(t, receiveRetryResult(t, result), vivid.ErrorClusterStoreOutcomeUnknown)
	record, err := store.Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, "committed", string(record.Value))
	require.EqualValues(t, 1, writes.Load())
	handler := system.remotingEnvelopHandler.(*controlEnvelopHandler)
	require.NoError(t, handler.NetworkEnvelopHandler.HandleRemotingEnvelop(late.system, late.sender, late.receiver, late.message))
	require.NoError(t, store.Delete(context.Background(), "one", record.Revision))
	require.EqualValues(t, 2, writes.Load())
}

func TestClusterStore_TCPPartitionAndLeaderRecovery(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	old := n.leader(t, 1, 2, 3)
	system := newRemoteControlSystem(t, n, nil, func(s *System) { attachRuntimeStore(t, s, n) })
	store := system.Cluster().Store("app")
	revision, err := store.Create(context.Background(), "one", []byte("before"))
	require.NoError(t, err)
	key, err := clusterstore.BusinessKey("app", "one")
	require.NoError(t, err)
	n.partition(old)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			majority = append(majority, id)
		}
	}
	n.leader(t, majority...)
	_, err = store.CompareAndSwap(context.Background(), "one", revision, []byte("after"))
	require.NoError(t, err)
	// 隔离的旧 Leader 不得用本地旧值冒充一致性读取，也不能确认写入成功。
	response, err := n.systems[old].Ask(n.refs[old], clusterstore.RaftRuntimeGet{Key: key, Timeout: 100 * time.Millisecond}, time.Second).Result()
	require.NoError(t, err)
	require.Error(t, response.(clusterstore.RaftRuntimeRecord).Err)
	response, err = n.systems[old].Ask(n.refs[old], clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.BusinessPut, Key: key, Value: []byte("forbidden"), ExpectedRevision: revision.Index}, Timeout: 100 * time.Millisecond}, time.Second).Result()
	require.NoError(t, err)
	require.Error(t, response.(clusterstore.RaftRuntimeExecution).Err)
	n.partition()
	current, err := store.Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, "after", string(current.Value))
	n.committed(t, current.Revision.Index, 1, 2, 3)
}
