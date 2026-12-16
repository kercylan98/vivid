package actor

import (
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

// operationMetricsGate 阻塞一次存储调用的指标入口，用于真实系统的线程与生命周期交错；
// 真正阻塞 WAL Sync 的验证位于 clusterstore，不把此入口等待冒充磁盘延迟。
type operationMetricsGate struct {
	metrics.Metrics
	armed   atomic.Bool
	entered chan struct{}
	resume  chan struct{}
}

type operationGateGauge struct {
	metrics.Gauge
	gate *operationMetricsGate
}

func (m *operationMetricsGate) Gauge(name string) metrics.Gauge {
	gauge := m.Metrics.Gauge(name)
	if name == metrics.CoordinationStorageInProgressGauge {
		return operationGateGauge{Gauge: gauge, gate: m}
	}
	return gauge
}

func (g operationGateGauge) Inc() {
	g.Gauge.Inc()
	if g.gate.armed.CompareAndSwap(true, false) {
		close(g.gate.entered)
		<-g.gate.resume
	}
}

func newOperationMetricsGate(t *testing.T) *operationMetricsGate {
	t.Helper()
	gate := &operationMetricsGate{Metrics: metrics.NewDefaultMetrics(), entered: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	return gate
}

func TestSystem_RaftOperationsHigherTermAfterStall(t *testing.T) {
	gate := newOperationMetricsGate(t)
	n := newRaftRuntimeNetwork(t, false, nil, vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(gate))
	// 清理先释放阻塞，再执行网络助手注册的系统停止。
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	// 本例故意阻塞存储，只观察角色；不要让通用就绪读取介入待验证的持久化交错。
	// 后续提案及 committed 负责确认多数派，只重试明确未提案的非 Leader 拒绝。
	execute := func(command clusterstore.Command, ids ...uint64) (uint64, clusterstore.RaftRuntimeExecution) {
		for range 3 {
			var id uint64
			require.Eventually(t, func() bool {
				id = 0
				for _, candidate := range ids {
					value, err := n.systems[candidate].Ask(n.refs[candidate], clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
					if err != nil {
						return false
					}
					status := value.(clusterstore.RaftRuntimeStatus)
					if status.Err != nil {
						return false
					}
					if status.Role == clusterstore.RaftLeader {
						if id != 0 {
							return false
						}
						id = candidate
					}
				}
				return id != 0
			}, 8*time.Second, 20*time.Millisecond)
			result := n.execute(t, id, command)
			if errors.Is(result.Err, clusterstore.ErrRaftNotLeader) && !errors.Is(result.Err, clusterstore.ErrRaftOutcomeUnknown) && result.Index == 0 {
				continue
			}
			require.NoError(t, result.Err)
			return id, result
		}
		t.Fatal("未找到可接纳提案的 Leader")
		return 0, clusterstore.RaftRuntimeExecution{}
	}
	old, base := execute(clusterstore.Command{Operation: clusterstore.Put, Key: "base"}, 1, 2, 3)
	n.committed(t, base.Index, 1, 2, 3)
	gate.armed.Store(true)
	pending := n.systems[old].Ask(n.refs[old], clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: "stalled"}, Timeout: time.Minute}, 5*time.Second)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("存储调用没有进入阻塞点")
	}
	status := n.status(t, old)
	require.True(t, status.Busy)
	require.Equal(t, base.Index, status.Applied, "提案刷盘期间不提前应用")
	local := n.get(t, old, "base")
	require.True(t, local.Exists, "提案刷盘期间本地诊断仍可读取已应用状态")
	// 重复启动消息不能在后台操作期间重新读取或替换共识状态。
	n.systems[old].Tell(n.refs[old], new(vivid.OnLaunch))
	n.partition(old)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			majority = append(majority, id)
		}
	}
	leader, accepted := execute(clusterstore.Command{Operation: clusterstore.Put, Key: "majority", Value: []byte("new")}, majority...)
	n.committed(t, accepted.Index, majority...)
	n.partition()
	require.Eventually(t, func() bool {
		status := n.status(t, old)
		return status.Busy && status.QueuedOperations != 0 && status.Role == clusterstore.RaftFollower
	}, 2*time.Second, 5*time.Millisecond, "高任期先撤销旧角色，授票与复制确认仍等待持久化顺序")
	close(gate.resume)
	result, err := pending.Result()
	require.NoError(t, err)
	require.ErrorIs(t, result.(clusterstore.RaftRuntimeExecution).Err, clusterstore.ErrRaftOutcomeUnknown)
	n.committed(t, accepted.Index, 1, 2, 3)
	require.Eventually(t, func() bool { return n.status(t, old).Term >= n.status(t, leader).Term }, 2*time.Second, 5*time.Millisecond)
	require.False(t, n.get(t, old, "stalled").Exists)
	require.Equal(t, []byte("new"), n.get(t, old, "majority").Value)
	again, err := pending.Result()
	require.NoError(t, err)
	require.Equal(t, result, again)
}

func TestSystem_RaftOperationsStopWaitsForStorage(t *testing.T) {
	gate := newOperationMetricsGate(t)
	address := admissionSystemAddress(t)
	path := filepath.Join(t.TempDir(), "node.wal")
	o := coordinationTestOptions(path, address)
	s := publicVirtualSystem(t, address, testCoordinationOption(o), vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(gate))
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	waitCoordinationLeader(t, s)
	ref, err := NewRef(address, "/"+coordinationActorName)
	require.NoError(t, err)
	gate.armed.Store(true)
	pending := s.Ask(ref, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: "saved"}, Timeout: time.Minute}, 3*time.Second)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("未进入持久化调用")
	}
	_, err = s.coordinationStatus(time.Second).Result()
	require.NoError(t, err, "持久化等待不能占用状态查询入口")
	require.ErrorIs(t, s.Stop(40*time.Millisecond), vivid.ErrorActorSystemStopFailed)
	config := coordinationInitialConfig(s.options.ClusterOptions, o.NodeID)
	_, err = clusterstore.OpenRaftStorage(path, config)
	require.ErrorIs(t, err, clusterstore.ErrJournalInUse)
	close(gate.resume)
	result, err := pending.Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
	require.NoError(t, s.Stop(3*time.Second))
	recovered, err := clusterstore.OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer recovered.Close()
	last, err := recovered.LastIndex()
	require.NoError(t, err)
	require.Equal(t, result.(clusterstore.RaftRuntimeExecution).Index, last, "初始化登记也占用日志位置，核对实际业务提案末尾")
}

func TestSystem_RaftOperationsSlowFollowerDiagnostics(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	base := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "base", Value: []byte("saved")})
	n.committed(t, base, 1, 2, 3)
	slow := leader%3 + 1
	require.NoError(t, n.systems[slow].Stop(3*time.Second))
	gate := newOperationMetricsGate(t)
	n.start(t, slow, false, vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(gate))
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	n.committed(t, base, slow)
	gate.armed.Store(true)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("副本未进入授票或复制持久化入口")
	}
	status := n.status(t, slow)
	require.True(t, status.Busy)
	require.Equal(t, clusterstore.RaftFollower, status.Role)
	require.Equal(t, []byte("saved"), n.get(t, slow, "base").Value, "副本等待期间仍可读取已应用数据")
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != slow {
			majority = append(majority, id)
		}
	}
	leader = n.leader(t, majority...)
	accepted := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "after", Value: []byte("new")})
	n.committed(t, accepted, majority...)
	require.False(t, n.get(t, slow, "after").Exists, "等待中的副本不能提前应用后续提交")
	close(gate.resume)
	n.committed(t, accepted, 1, 2, 3)
	require.Equal(t, []byte("new"), n.get(t, slow, "after").Value)
}
