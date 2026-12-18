package actor

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/gossip"
	"github.com/stretchr/testify/require"
)

func TestRaftControlDiscovery_ContactSnapshots(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	source := coordinationTestSystem(t, o)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	prepare, err := source.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 4, Address: admissionSystemAddress(t)}).Result()
	require.NoError(t, err)
	caller := publicVirtualSystem(t, admissionSystemAddress(t))
	config := coordinationInitialConfig(source.options.ClusterOptions, 1)
	client, err := newRaftControlClient(caller, config, map[uint64]vivid.ActorRef{1: source.coordinationRef})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := client.askRef(ctx, source.coordinationRef, 0, &clusterstore.RaftControlRequest{Operation: clusterstore.RaftControlDiscover})
	require.NoError(t, err)
	members, err := clusterstore.RaftControlRegistration(config, response)
	require.NoError(t, err)
	old := client.contacts.Load()
	require.NoError(t, client.publishContacts(source.coordinationRef, response, members))
	current := client.contacts.Load()
	require.Nil(t, old.routes[4])
	require.Equal(t, prepare.Address, current.routes[4].GetAddress())
	// 旧版本不能回退已发布表；同版本增删或高版本改址也不能替换已有身份。
	stale := *response
	stale.Revision--
	require.NoError(t, client.publishContacts(source.coordinationRef, &stale, members[:1]))
	require.Same(t, current, client.contacts.Load())
	conflict := append([]clusterstore.RegisteredMember(nil), members...)
	conflict[1].Address = "conflict:9104"
	require.Error(t, client.publishContacts(source.coordinationRef, response, conflict))
	newer := *response
	newer.Revision++
	require.Error(t, client.publishContacts(source.coordinationRef, &newer, members[:1]))
	wrong, err := NewRef(admissionSystemAddress(t), source.coordinationRef.GetPath())
	require.NoError(t, err)
	require.Error(t, client.publishContacts(wrong, &newer, members))
	wrongPath, err := NewRef(source.coordinationRef.GetAddress(), "/@shard-0")
	require.NoError(t, err)
	require.Error(t, client.publishContacts(wrongPath, response, members))
	require.Same(t, current, client.contacts.Load())
	// 多个调用同时刷新，旧不可变快照仍保持可读；终结后无后台刷新任务。
	var wg sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); errors <- client.discoverContact(ctx, source.coordinationRef) }()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	require.Equal(t, []uint64{1, 4}, client.contacts.Load().peers)
	require.Equal(t, []uint64{1}, old.peers)
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	require.ErrorIs(t, client.discoverContact(cancelled, source.coordinationRef), context.Canceled)
}

type discoveryOrderedSnapshot struct {
	vivid.ClusterSnapshot
	members []vivid.ClusterMember
}

func (s discoveryOrderedSnapshot) Members() []vivid.ClusterMember { return slices.Clone(s.members) }

func TestRaftControlDiscovery_SharesBudgetPastSilentNonReplicas(t *testing.T) {
	initial := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), admissionSystemAddress(t))
	initial.HeartbeatInterval, initial.ElectionMin, initial.ElectionMax = 20*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
	source := coordinationTestSystem(t, initial)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	admin, err := NewClusterManagement(source)
	require.NoError(t, err)
	targetAddress := admissionSystemAddress(t)
	prepared, err := admin.PrepareNode(clusterstore.CoordinationLearnerRequest{ID: 4, Address: targetAddress}).Result()
	require.NoError(t, err)
	joining := initial
	joining.NodeID, joining.Path, joining.Bootstrap = 4, filepath.Join(t.TempDir(), "target.wal"), prepared.Bootstrap
	target := coordinationTestSystem(t, joining, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	probed := make(chan string, 8)
	target.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: target.remotingEnvelopHandler, hold: func(p probeRequest) bool {
		if request, ok := p.message.(*clusterstore.RaftControlRequest); ok && request.Operation == clusterstore.RaftControlDiscover {
			probed <- targetAddress
		}
		return false
	}}
	require.NoError(t, target.Start())
	_, err = admin.AddNode(4, 5*time.Second).Result()
	require.NoError(t, err)
	configuration, err := admin.Configuration(time.Second).Result()
	require.NoError(t, err)
	// 只重试明确未提案的学习者未就绪；旧 Leader 被移出 voter 后可能先失去回执。
	// 同步等待本次提案结束，未知结果只读核对目标的最终配置，不再次提出变更。
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err = admin.ChangeMembers(vivid.CoordinationConfigurationChange{ExpectedVersion: configuration.Stable.Version, Voters: []uint64{4}, Learners: []uint64{1}}).Result()
		if !errors.Is(err, vivid.ErrorCoordinationLearnerNotReady) || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		require.ErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	}
	require.Eventually(t, func() bool {
		current, err := target.coordinationConfiguration(time.Second).Result()
		return err == nil && current.Pending == nil && current.Stable.Version == configuration.Stable.Version+1 &&
			slices.Equal(current.Stable.Voters, []uint64{4}) && slices.Equal(current.Stable.Learners, []uint64{1})
	}, 5*time.Second, 20*time.Millisecond)
	waitCoordinationLeader(t, target)
	result, err := target.Ask(target.coordinationRef, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: "discovery-budget", Value: []byte("preserved")}}, time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
	require.NoError(t, source.Stop(3*time.Second))

	caller := publicVirtualSystem(t, admissionSystemAddress(t), vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName(initial.GroupID), vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0)))
	require.NoError(t, caller.clusterReady(time.Second).Wait())
	baseline, err := caller.clusterSnapshot(time.Second).Result()
	require.NoError(t, err)
	var members []vivid.ClusterMember
	var expected []string
	for range 4 {
		address := admissionSystemAddress(t)
		decoy := NewSystem(vivid.WithActorSystemRemoting(address), vivid.WithActorSystemLogger(&loggerProbe{}))
		decoy.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: decoy.remotingEnvelopHandler, hold: func(p probeRequest) bool {
			if request, ok := p.message.(*clusterstore.RaftControlRequest); ok && request.Operation == clusterstore.RaftControlDiscover {
				probed <- address
				return true // 确认真实TCP请求已到达，但没有副本也不回Discovery。
			}
			return false
		}}
		require.NoError(t, decoy.Start())
		t.Cleanup(func() { require.NoError(t, decoy.Stop(3*time.Second)) })
		require.NoError(t, caller.Probe(decoy.Ref(), time.Second).Wait())
		members = append(members, vivid.ClusterMember{ID: address, Address: address, Status: vivid.ClusterMemberStatusUp})
		expected = append(expected, address)
	}
	require.NoError(t, caller.Probe(target.Ref(), time.Second).Wait())
	members = append(members, vivid.ClusterMember{ID: targetAddress, Address: targetAddress, Status: vivid.ClusterMemberStatusUp})
	expected = append(expected, targetAddress)
	ordered := discoveryOrderedSnapshot{ClusterSnapshot: baseline, members: members}
	// 测试只固定合法视图的顺序；发现和业务读取仍经过真实TCP与已迁移的Raft副本。
	snapshotRef, err := caller.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(gossip.SnapshotRequest); ok {
			ctx.Reply(ordered)
		}
	}))
	require.NoError(t, err)
	caller.gossipRef = snapshotRef
	client, err := newRaftControlClient(caller, coordinationInitialConfig(source.options.ClusterOptions, 1), map[uint64]vivid.ActorRef{1: source.coordinationRef})
	require.NoError(t, err)
	client.contact = 3 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	response, err := client.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "discovery-budget")
	require.NoError(t, err, "沉默的非副本不能耗尽后续发现和读取的全部预算")
	require.NoError(t, response.Err())
	require.Equal(t, []byte("preserved"), response.Value)
	require.Equal(t, []uint64{1, 4}, client.contacts.Load().peers)
	var actual []string
	for range expected {
		actual = append(actual, receiveRetryResult(t, probed))
	}
	require.Equal(t, expected, actual, "锁定在四个不响应入口后才发现新副本的真实探测顺序")
}
