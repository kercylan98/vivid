package actor

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/stretchr/testify/require"
)

// configurationAckHandler 在真实复制确认入队后记录位置，不把副本本地应用当作 Leader 已收到确认。
type configurationAckHandler struct {
	remoting.NetworkEnvelopHandler
	mu      sync.Mutex
	matches map[uint64]uint64
}

func (h *configurationAckHandler) HandleRemotingEnvelop(system bool, sender, receiver string, message any) error {
	if err := h.NetworkEnvelopHandler.HandleRemotingEnvelop(system, sender, receiver, message); err != nil {
		return err
	}
	if wire, ok := message.(*clusterstore.RaftWire); ok {
		packet, err := clusterstore.DecodeRaftPacket(wire.Data)
		if err == nil && packet.Type == clusterstore.RaftAppendResponse && !packet.Reject {
			h.mu.Lock()
			h.matches[packet.From] = max(h.matches[packet.From], packet.Index)
			h.mu.Unlock()
		}
	}
	return nil
}

func TestSystem_RaftConfigurationChangeStableResult(t *testing.T) {
	initial := clusterstore.RaftConfig{GroupID: "configuration-change", Voters: []uint64{1, 2}, Learners: []uint64{3}}
	n := newRaftRuntimeConfiguration(t, false, nil, initial)
	leader := n.leader(t, 1, 2)
	index := n.propose(t, leader, "before-change")
	n.committed(t, index, 1, 2, 3)
	message := clusterstore.RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{3}, Learners: []uint64{1, 2}}
	var changed clusterstore.RaftRuntimeConfigurationResult
	require.Eventually(t, func() bool {
		result, err := n.systems[leader].Ask(n.refs[leader], message, 7*time.Second).Result()
		require.NoError(t, err)
		changed = result.(clusterstore.RaftRuntimeConfigurationResult)
		if errors.Is(changed.Err, clusterstore.ErrRaftLearnerNotReady) {
			return false // 明确未追加的拒绝可以重试，未知结果不得重新提案。
		}
		require.NoError(t, changed.Err)
		return true
	}, 8*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 2, changed.Version)
	require.Greater(t, changed.Index, index)
	status := n.status(t, leader)
	require.EqualValues(t, 2, status.ConfigurationVersion)
	require.False(t, status.Joint)
	require.False(t, status.PendingConfiguration)
	require.True(t, status.Learner, "成功结果允许原 Leader 同时失去投票权")
	require.EqualValues(t, 3, n.leader(t, 3))
	index = n.propose(t, 3, "after-change")
	n.committed(t, index, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		require.EqualValues(t, 2, n.status(t, id).ConfigurationVersion)
		require.Equal(t, []byte("before-change"), n.get(t, id, "before-change").Value)
	}
}

func TestSystem_RaftConfigurationChangeContinuesAfterLeaderStop(t *testing.T) {
	initial := clusterstore.RaftConfig{GroupID: "configuration-recovery", Voters: []uint64{1, 2, 3}, Learners: []uint64{4, 5}}
	handlers := make(map[uint64]*configurationAckHandler)
	n := newRaftRuntimeConfigurationWithSystem(t, false, nil, initial, false, nil, func(id uint64, system *System) {
		handler := &configurationAckHandler{NetworkEnvelopHandler: system.remotingEnvelopHandler, matches: make(map[uint64]uint64)}
		handlers[id] = handler
		system.remotingEnvelopHandler = handler
	})
	leader := n.leader(t, 1, 2, 3)
	acknowledgments := handlers[leader]
	index := n.propose(t, leader, "before-joint")
	n.committed(t, index, 1, 2, 3, 4, 5)
	// 联合配置准备会核对本任 Match，隔离前须等两个 Learner 的真实确认已处理。
	require.Eventually(t, func() bool {
		acknowledgments.mu.Lock()
		ready := acknowledgments.matches[4] >= index && acknowledgments.matches[5] >= index
		acknowledgments.mu.Unlock()
		return ready && !n.status(t, leader).Busy
	}, 3*time.Second, 10*time.Millisecond)
	n.partition(4, 5)
	message := clusterstore.RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{4, 5}, Learners: []uint64{1, 2, 3}, Timeout: time.Minute}
	pending := n.systems[leader].Ask(n.refs[leader], message, 10*time.Second)
	require.Eventually(t, func() bool {
		for id := uint64(1); id <= 3; id++ {
			if !n.status(t, id).Joint {
				return false
			}
		}
		return true
	}, 3*time.Second, 10*time.Millisecond)
	require.Less(t, n.status(t, leader).Commit, index+1, "旧多数派健康也不能独自提交联合记录")
	require.NoError(t, n.systems[leader].Stop(3*time.Second))
	delete(n.systems, leader)
	result, err := pending.Result()
	require.NoError(t, err)
	unknown := result.(clusterstore.RaftRuntimeConfigurationResult)
	require.ErrorIs(t, unknown.Err, clusterstore.ErrRaftOutcomeUnknown)
	require.ErrorIs(t, unknown.Err, clusterstore.ErrRaftRuntimeClosed)
	// 原等待者与 Leader 都已退出；其余节点恢复通信后须自行选举并完成原变更。
	n.partition(leader)
	next := n.leader(t, 4, 5)
	index = n.propose(t, next, "after-handoff")
	var active []uint64
	for id := uint64(1); id <= 5; id++ {
		if id != leader {
			active = append(active, id)
		}
	}
	n.committed(t, index, active...)
	for _, id := range active {
		status := n.status(t, id)
		require.EqualValues(t, 2, status.ConfigurationVersion)
		require.False(t, status.Joint)
	}
	n.start(t, leader, false)
	n.partition()
	n.committed(t, index, leader)
	require.EqualValues(t, 2, n.status(t, leader).ConfigurationVersion)
	require.Equal(t, []byte("after-handoff"), n.get(t, leader, "after-handoff").Value)
}
