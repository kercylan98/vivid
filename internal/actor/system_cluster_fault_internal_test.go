package actor

import (
	"net"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/stretchr/testify/require"
)

type raftRuntimeDirection struct{ from, to uint64 }

// 故障只用于显式启用的测试连接。Blackout 丢弃完整帧，不模拟 TCP 字节丢失；
// FailConnections 在握手后拒绝有限次新连接，正反方向分别计数。
type raftRuntimeFault struct {
	Delay, Jitter   time.Duration
	Blackout        bool
	Disconnect      bool // 拒绝此方向新连接；切换规则时已有连接统一关闭
	FailConnections int
}

type raftRuntimeFaultState struct {
	raftRuntimeFault
	frames, dropped, delayed, rejected, forwarded int
}

func (n *raftRuntimeNetwork) setFaults(t *testing.T, faults map[raftRuntimeDirection]raftRuntimeFault) {
	t.Helper()
	next := make(map[raftRuntimeDirection]*raftRuntimeFaultState, len(faults))
	for direction, fault := range faults {
		require.NotZero(t, direction.from)
		require.NotZero(t, direction.to)
		require.GreaterOrEqual(t, fault.Delay, fault.Jitter)
		require.GreaterOrEqual(t, fault.Jitter, time.Duration(0))
		require.LessOrEqual(t, fault.Delay+fault.Jitter, 250*time.Millisecond)
		require.GreaterOrEqual(t, fault.FailConnections, 0)
		require.LessOrEqual(t, fault.FailConnections, 32)
		next[direction] = &raftRuntimeFaultState{raftRuntimeFault: fault}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.generation++
	n.faults = next
	if n.delayed == nil {
		// 每个方向串行转发，最多同时保留八个延迟帧，无额外排队或逐帧 goroutine。
		n.delayed = make(chan struct{}, 8)
	}
	for link := range n.links {
		link.close()
	}
}

func (n *raftRuntimeNetwork) rejectFaultConnectionLocked(from, to uint64) bool {
	fault := n.faults[raftRuntimeDirection{from, to}]
	if fault == nil {
		return false
	}
	if fault.Disconnect {
		fault.rejected++
		return true
	}
	if fault.FailConnections == 0 {
		return false
	}
	fault.FailConnections--
	fault.rejected++
	return true
}

func (n *raftRuntimeNetwork) faultStats(direction raftRuntimeDirection) raftRuntimeFaultState {
	n.mu.Lock()
	defer n.mu.Unlock()
	if fault := n.faults[direction]; fault != nil {
		return *fault
	}
	return raftRuntimeFaultState{}
}

func (n *raftRuntimeNetwork) forwardFaultFrames(link *raftRuntimeLink, dst, src net.Conn, from, to uint64) {
	var header [12]byte
	for {
		// 与真实传输同样限制单帧大小；快照由传输层分帧，不无限缓冲整个流。
		frame, err := remoting.ReadFrame(src, header[:], remoting.FrameReadLimits{MaxControlLen: 4 << 10, MaxDataLen: 4 << 20})
		if err != nil {
			return
		}
		n.mu.Lock()
		fault := n.faults[raftRuntimeDirection{from, to}]
		var delay time.Duration
		blackout := false
		if fault != nil {
			fault.frames++
			blackout = fault.Blackout
			delay = fault.Delay + time.Duration(fault.frames%3-1)*fault.Jitter
			if blackout {
				fault.dropped++
			} else if delay > 0 {
				fault.delayed++
			}
		}
		n.mu.Unlock()
		if blackout {
			continue
		}
		if delay > 0 {
			select {
			case n.delayed <- struct{}{}:
			default:
				// 超出固定保留上限即断链，不创建无界等待者。
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-link.done:
				timer.Stop()
				<-n.delayed
				return
			}
			<-n.delayed
		}
		if _, err := frame.WriteTo(dst); err != nil {
			return
		}
		if fault != nil {
			n.mu.Lock()
			fault.forwarded++
			n.mu.Unlock()
		}
	}
}

func TestClusterAcceptanceNetworkMatrix(t *testing.T) {
	t.Run("delay_jitter", func(t *testing.T) {
		for _, profile := range []struct {
			name                     string
			delay, jitter, heartbeat time.Duration
			electionMin, electionMax time.Duration
		}{
			{"local", 3 * time.Millisecond, 2 * time.Millisecond, 20 * time.Millisecond, time.Second, 2 * time.Second},
			{"cross_region", 50 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond, time.Second, 1500 * time.Millisecond},
		} {
			t.Run(profile.name, func(t *testing.T) {
				n := newRaftRuntimeConfigurationTuned(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, false, func(options *clusterstore.RaftActorOptions) {
					options.HeartbeatInterval = profile.heartbeat
					options.ElectionMin, options.ElectionMax = profile.electionMin, profile.electionMax
				})
				leader := n.leader(t, 1, 2, 3)
				faults := make(map[raftRuntimeDirection]raftRuntimeFault)
				for from := uint64(1); from <= 3; from++ {
					for to := uint64(1); to <= 3; to++ {
						if from != to {
							faults[raftRuntimeDirection{from, to}] = raftRuntimeFault{Delay: profile.delay, Jitter: profile.jitter}
						}
					}
				}
				n.setFaults(t, faults)
				// 故障切换会关闭原连接，必须在新链路上重新确认多数派，而不能沿用旧 Leader。
				leader = n.leader(t, 1, 2, 3)
				for _, value := range []string{"jitter-one", "jitter-two", "jitter-three"} {
					index := n.propose(t, leader, value)
					n.committed(t, index, 1, 2, 3)
				}
				var delayed int
				for direction := range faults {
					delayed += n.faultStats(direction).delayed
				}
				require.Greater(t, delayed, 0, "必须实际经过延迟路径")
				n.setFaults(t, nil)
				require.Eventually(t, func() bool { return len(n.delayed) == 0 }, time.Second, time.Millisecond, "恢复时取消旧链路等待并归还延迟额度")
				index := n.propose(t, n.leader(t, 1, 2, 3), "after-jitter")
				n.committed(t, index, 1, 2, 3)
				for id := uint64(1); id <= 3; id++ {
					require.Equal(t, []byte("jitter-three"), n.get(t, id, "jitter-three").Value)
				}
			})
		}
	})

	t.Run("directional_frame_blackout", func(t *testing.T) {
		n := newRaftRuntimeNetwork(t, false, nil)
		old := n.leader(t, 1, 2, 3)
		index := n.propose(t, old, "before-blackout")
		n.committed(t, index, 1, 2, 3)
		faults := make(map[raftRuntimeDirection]raftRuntimeFault)
		var majority []uint64
		for id := uint64(1); id <= 3; id++ {
			if id != old {
				majority = append(majority, id)
				faults[raftRuntimeDirection{old, id}] = raftRuntimeFault{Blackout: true}
				faults[raftRuntimeDirection{id, old}] = raftRuntimeFault{}
			}
		}
		n.setFaults(t, faults)
		next := n.leader(t, majority...)
		result, err := n.systems[old].Ask(n.refs[old], clusterstore.RaftRuntimeExecute{
			Command: clusterstore.Command{Operation: clusterstore.Put, Key: "blackout-minority", Value: []byte("forbidden")}, Timeout: 60 * time.Millisecond,
		}, time.Second).Result()
		require.NoError(t, err)
		require.Error(t, result.(clusterstore.RaftRuntimeExecution).Err, "单向失联节点不能报告成功提交")
		index = n.propose(t, next, "blackout-majority")
		n.committed(t, index, majority...)
		// 已退为 Follower 的旧 Leader 未必主动发包；显式往返验证两个方向的故障规则。
		target, err := NewRef(n.refs[old].GetAddress(), n.refs[old].GetPath())
		require.NoError(t, err)
		// Probe 独立执行，观察循环只读取计数；重连预算不被一秒轮询窗口和阻塞回调截断。
		probe := n.systems[next].Probe(target, 3*time.Second)
		require.Eventually(t, func() bool {
			var dropped, reverse int
			for _, id := range majority {
				dropped += n.faultStats(raftRuntimeDirection{old, id}).dropped
				reverse += n.faultStats(raftRuntimeDirection{id, old}).forwarded
			}
			return dropped > 0 && reverse > 0
		}, 8*time.Second, 10*time.Millisecond, "验证单向丢整帧，反方向仍传输")
		require.Error(t, probe.Wait(), "单向丢帧时显式往返探测不能成功")
		n.setFaults(t, nil)
		n.committed(t, index, 1, 2, 3)
		for id := uint64(1); id <= 3; id++ {
			require.Equal(t, []byte("blackout-majority"), n.get(t, id, "blackout-majority").Value)
			require.False(t, n.get(t, id, "blackout-minority").Exists)
		}
	})

	t.Run("repeated_connection_failure", func(t *testing.T) {
		n := newRaftRuntimeNetwork(t, false, nil)
		leader := n.leader(t, 1, 2, 3)
		lagger := leader%3 + 1
		faults := make(map[raftRuntimeDirection]raftRuntimeFault)
		var majority []uint64
		for id := uint64(1); id <= 3; id++ {
			if id != lagger {
				majority = append(majority, id)
				faults[raftRuntimeDirection{lagger, id}] = raftRuntimeFault{FailConnections: 3}
				faults[raftRuntimeDirection{id, lagger}] = raftRuntimeFault{FailConnections: 3}
			}
		}
		n.setFaults(t, faults)
		require.Eventually(t, func() bool {
			for direction := range faults {
				if n.faultStats(direction).rejected >= 2 {
					return true
				}
			}
			return false
		}, 3*time.Second, 5*time.Millisecond, "等待同一方向真实发生重复接入失败")
		index := n.propose(t, n.leader(t, majority...), "during-reconnect")
		n.committed(t, index, majority...)
		n.setFaults(t, nil)
		n.committed(t, index, 1, 2, 3)
		index = n.propose(t, n.leader(t, 1, 2, 3), "after-reconnect")
		n.committed(t, index, 1, 2, 3)
		for id := uint64(1); id <= 3; id++ {
			require.Equal(t, []byte("during-reconnect"), n.get(t, id, "during-reconnect").Value)
			require.Equal(t, []byte("after-reconnect"), n.get(t, id, "after-reconnect").Value)
		}
	})
}
