package clusterstore

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/stretchr/testify/require"
)

func configurationSnapshotPacket(t testing.TB, m RaftMessage) SnapshotPacket {
	t.Helper()
	digest, err := snapshotTransferDigest(*m.Snapshot)
	require.NoError(t, err)
	return SnapshotPacket{Type: SnapshotChunk, ID: SnapshotTransferID{Cluster: m.Cluster, Session: [16]byte{1}, Digest: digest, From: m.From, To: m.To, Term: m.Term, Request: m.Request, Index: m.Index, LogTerm: m.LogTerm, Size: uint64(len(m.Snapshot.Data))}, Data: m.Snapshot.Data[:min(SnapshotChunkBytes, len(m.Snapshot.Data))]}
}

// configurationSnapshotNetwork 保留一个旧视图副本，让原 Learner 在配置变更后压缩日志。
func configurationSnapshotNetwork(t testing.TB, joint bool, records int) *raftNetwork {
	t.Helper()
	network := knownConfigurationNetwork(t)
	network.blocked[3] = true
	leader := network.nodes[1]
	for version := 0; version < 2; version++ {
		voters := []uint64{1, 4, 5}
		if version == 1 {
			voters = []uint64{2, 4, 5}
		}
		learners := []uint64{2, 3}
		if version == 1 {
			learners = []uint64{1, 3}
		}
		_, out, err := leader.proposeConfiguration(voters, learners)
		require.NoError(t, err)
		network.queue = out
		drainConfigurationNetwork(t, network)
		if version == 1 && joint {
			break
		}
		_, out, err = leader.completeConfiguration()
		require.NoError(t, err)
		network.queue = out
		drainConfigurationNetwork(t, network)
		if version == 0 {
			network.campaign(t, 4)
			drainConfigurationNetwork(t, network)
			leader = network.nodes[4]
		}
	}
	store := Store{index: leader.hard.Commit}
	for i := range records {
		index, out, err := leader.Propose([]byte("snapshot-state"))
		require.NoError(t, err)
		network.queue = out
		drainConfigurationNetwork(t, network)
		_, err = store.Apply(index, Command{Operation: Put, Key: fmt.Sprint(i), Value: bytes.Repeat([]byte{byte(i)}, maxValueBytes)})
		require.NoError(t, err)
	}
	require.Equal(t, RaftLeader, leader.role)
	require.NoError(t, leader.Compact(store.Snapshot()))
	require.True(t, leader.peers[3].snapshot)
	require.Nil(t, network.nodes[3].configuration)
	return network
}

func TestRaftConfigurationSnapshotCatchup_CompleteMessage(t *testing.T) {
	for _, joint := range []bool{false, true} {
		t.Run(fmt.Sprint(joint), func(t *testing.T) {
			network := configurationSnapshotNetwork(t, joint, 0)
			leader, follower := network.nodes[4], network.nodes[3]
			out, err := leader.SendSnapshot(3)
			require.NoError(t, err)
			require.Len(t, out, 1)
			require.True(t, validRaftMessage(out[0]))
			require.True(t, follower.validMessage(out[0]))
			// 完整消息用于核心调用；线上仍必须使用有界分块，不扩张普通包格式。
			message := out[0]
			reply, err := follower.Step(message)
			require.NoError(t, err)
			require.Equal(t, leader.quorum(), follower.quorum())
			require.Equal(t, leader.configurationVersion(), follower.configurationVersion())
			require.Equal(t, leader.hard.Commit, follower.hard.Commit)
			require.Len(t, reply, 1)
			require.Equal(t, message.Index, reply[0].Match)
			// 完整快照确认丢失后重发，不重新安装或回退配置。
			before := network.disks[3].state
			_, err = follower.Step(message)
			require.NoError(t, err)
			require.Equal(t, before, network.disks[3].state)
			out, err = leader.Step(reply[0])
			require.NoError(t, err)
			network.queue = out
			delete(network.blocked, 3)
			drainConfigurationNetwork(t, network)
			if joint {
				_, out, err = leader.completeConfiguration()
				require.NoError(t, err)
				network.queue = out
				drainConfigurationNetwork(t, network)
			}
			index, out, err := leader.Propose([]byte("after-snapshot"))
			require.NoError(t, err)
			network.queue = out
			drainConfigurationNetwork(t, network)
			require.Equal(t, index, follower.hard.Commit)
			require.EqualValues(t, 3, follower.configurationVersion())
		})
	}
}

func TestRaftConfigurationSnapshotCatchup_ChunkedWAL(t *testing.T) {
	for _, joint := range []bool{false, true} {
		t.Run(fmt.Sprint(joint), func(t *testing.T) {
			network := configurationSnapshotNetwork(t, joint, 5)
			config := network.nodes[3].config
			path := filepath.Join(t.TempDir(), "lagging.wal")
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			defer func() { storage.Close() }()
			follower, err := NewRaftNode(storage)
			require.NoError(t, err)
			budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
			require.NoError(t, err)
			sender, err := NewRaftSnapshotTransfer(network.nodes[4], budget)
			require.NoError(t, err)
			defer sender.Close()
			receiver, err := NewRaftSnapshotTransfer(follower, budget)
			require.NoError(t, err)
			defer receiver.Close()
			now := time.Now()
			transport := configurationSnapshotTCP(t)
			frame, err := sender.Send(3, now)
			require.NoError(t, err)
			for count := 0; frame != nil; count++ {
				require.Less(t, count, 30)
				packet := transport(frame, false)
				require.Greater(t, packet.ID.Size, uint64(4<<20))
				ack, _, err := receiver.Step(packet, now)
				require.NoError(t, err)
				response := transport(ack, true)
				if response.Done {
					before := follower.hard
					// 丢弃最终确认，再次收到相同末块只重发成功结果。
					ack, _, err = receiver.Step(packet, now)
					require.NoError(t, err)
					require.True(t, decodeTransferFrame(t, ack).Done)
					ack.Release()
					require.Equal(t, before, follower.hard)
				} else {
					require.Nil(t, follower.configuration, "业务和配置完整安装前不发布新多数派")
					require.Zero(t, follower.hard.Commit)
				}
				frame, _, err = sender.Step(response, now)
				require.NoError(t, err)
			}
			require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
			expected, err := network.nodes[4].Snapshot()
			require.NoError(t, err)
			actual, err := follower.Snapshot()
			require.NoError(t, err)
			require.Equal(t, expected, actual)
			require.Equal(t, network.nodes[4].quorum(), follower.quorum())
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, config)
			require.NoError(t, err)
			follower, err = NewRaftNode(storage)
			require.NoError(t, err)
			require.Equal(t, network.nodes[4].quorum(), follower.quorum())
			require.Equal(t, expected.Index, follower.hard.Commit)
			store, err := replayRaftStore(follower, &Store{}, func(RaftEntry, Result) { t.Fatal("快照恢复不能伪造逐条业务结果") })
			require.NoError(t, err)
			require.Equal(t, expected.Index, store.Index())
			for i := range 5 {
				record, exists := store.Get(fmt.Sprint(i))
				require.True(t, exists)
				require.Equal(t, bytes.Repeat([]byte{byte(i)}, maxValueBytes), record.Value, "真实分块安装和重启后须恢复完整业务状态")
			}
		})
	}
}

func configurationSnapshotTCP(t testing.TB) func(*SnapshotFrame, bool) SnapshotPacket {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	send, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { send.Close() })
	receive, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { receive.Close() })
	require.NoError(t, send.SetDeadline(time.Now().Add(20*time.Second)))
	require.NoError(t, receive.SetDeadline(time.Now().Add(20*time.Second)))
	return func(frame *SnapshotFrame, reverse bool) SnapshotPacket {
		t.Helper()
		write, read := send, receive
		if reverse {
			write, read = read, write
		}
		done := make(chan error, 1)
		go func() {
			_, err := remoting.NewDataFrame(frame.Bytes).WriteTo(write)
			frame.Release()
			done <- err
		}()
		wire, err := remoting.ReadFrame(read, nil, remoting.FrameReadLimits{MaxControlLen: 4 << 10, MaxDataLen: 4 << 20})
		require.NoError(t, <-done)
		require.NoError(t, err)
		packet, err := DecodeSnapshotPacket(wire.Data)
		require.NoError(t, err)
		return packet
	}
}

func TestRaftConfigurationSnapshotCatchup_RetainedSuffix(t *testing.T) {
	for _, joint := range []bool{false, true} {
		for _, conflict := range []bool{false, true} {
			t.Run(fmt.Sprintf("joint=%t/conflict=%t", joint, conflict), func(t *testing.T) {
				network := configurationSnapshotNetwork(t, joint, 0)
				leader := network.nodes[4]
				out, err := leader.SendSnapshot(3)
				require.NoError(t, err)
				message := out[0]
				entries := append([]RaftEntry(nil), network.disks[2].state.entries...)
				term := message.LogTerm
				if conflict {
					term++
					entries[len(entries)-1].Term = term
				}
				entries = append(entries, RaftEntry{Index: message.Index + 1, Term: term, Data: []byte("retained")})
				disk := &memoryRaftStorage{config: network.nodes[3].config}
				require.NoError(t, disk.Save(RaftUpdate{HardState: RaftHardState{Term: term, Commit: message.Index - 1}, Entries: entries}))
				follower, err := newRaftNode(disk)
				require.NoError(t, err)
				message.Term = term
				reply, err := follower.Step(message)
				require.NoError(t, err)
				require.Len(t, reply, 1)
				require.Equal(t, leader.quorum(), follower.quorum())
				if conflict {
					require.Empty(t, disk.state.entries)
				} else {
					require.Equal(t, entries[len(entries)-1:], disk.state.entries)
				}
			})
		}
	}
}

type configurationSnapshotStageStorage struct {
	*RaftStorage
	hook func(string) error
}

func (s *configurationSnapshotStageStorage) InstallSnapshot(snapshot RaftSnapshot) error {
	return s.installSnapshot(snapshot, s.hook)
}

func TestRaftConfigurationSnapshotCatchup_PublicationAndFailure(t *testing.T) {
	for _, stage := range []string{"", "snapshot", "candidate", "closed", "published", "installed"} {
		t.Run(stage, func(t *testing.T) {
			network := configurationSnapshotNetwork(t, false, 0)
			out, err := network.nodes[4].SendSnapshot(3)
			require.NoError(t, err)
			message := out[0]
			config := network.nodes[3].config
			path := filepath.Join(t.TempDir(), "target.wal")
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			defer func() { storage.Close() }()
			wrapped := &configurationSnapshotStageStorage{RaftStorage: storage}
			node, err := newRaftNode(wrapped)
			require.NoError(t, err)
			calls := 0
			wrapped.hook = func(at string) error {
				calls++
				require.Nil(t, node.configuration, "存储切换返回前不得发布配置")
				require.Zero(t, node.hard.Commit)
				require.Equal(t, config.Voters, node.quorum().incoming)
				if at == stage {
					return io.ErrUnexpectedEOF
				}
				return nil
			}
			reply, err := node.Step(message)
			require.Positive(t, calls)
			if stage == "" {
				require.NoError(t, err)
				require.Len(t, reply, 1)
				require.Equal(t, network.nodes[4].quorum(), node.quorum())
			} else {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Empty(t, reply)
				require.Nil(t, node.configuration)
				require.Zero(t, node.hard.Commit)
				require.NotNil(t, node.failed)
			}
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, config)
			require.NoError(t, err)
			node, err = NewRaftNode(storage)
			require.NoError(t, err)
			if stage == "" || stage == "published" || stage == "installed" {
				require.Equal(t, network.nodes[4].quorum(), node.quorum())
			} else {
				require.Nil(t, node.configuration)
			}
			reply, err = node.Step(message)
			require.NoError(t, err)
			require.Len(t, reply, 1)
			require.Equal(t, network.nodes[4].quorum(), node.quorum())
		})
	}
}

func TestRaftConfigurationSnapshotCatchup_RejectBeforeTermAndBudget(t *testing.T) {
	require.Less(t, raftSnapshotHeaderBytes+maxRaftCheckpointConfigurationBytes, SnapshotChunkBytes, "首块必须完整容纳配置元数据")
	network := configurationSnapshotNetwork(t, false, 0)
	leader, follower := network.nodes[4], network.nodes[3]
	out, err := leader.SendSnapshot(3)
	require.NoError(t, err)
	base := out[0]
	for _, mutate := range []func(*RaftMessage){
		func(m *RaftMessage) { m.Cluster[0] ^= 1 },
		func(m *RaftMessage) { m.From = 99 },
		func(m *RaftMessage) {
			body, _, err := splitRaftSnapshot(*m.Snapshot)
			require.NoError(t, err)
			progress := *leader.configuration
			progress.stable.Voters = []uint64{4, 5, 99}
			m.Snapshot.Data = append(raftSnapshotPrefix(m.Index, m.LogTerm, encodeRaftCheckpointConfiguration(&progress)), body...)
		},
		func(m *RaftMessage) { m.Snapshot.Data[raftSnapshotHeaderBytes+8] ^= 1 },
	} {
		m := base
		snapshot := *base.Snapshot
		snapshot.Data = bytes.Clone(snapshot.Data)
		m.Snapshot, m.Term = &snapshot, 99
		mutate(&m)
		hard, hint := follower.hard, follower.termHint
		_, err := follower.Step(m)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Equal(t, hard, follower.hard)
		require.Equal(t, hint, follower.termHint)
		budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
		require.NoError(t, err)
		transfer, err := NewRaftSnapshotTransfer(follower, budget)
		require.NoError(t, err)
		digest, err := snapshotTransferDigest(*m.Snapshot)
		require.NoError(t, err)
		p := SnapshotPacket{Type: SnapshotChunk, ID: SnapshotTransferID{Cluster: m.Cluster, Session: [16]byte{1}, Digest: digest, From: m.From, To: m.To, Term: m.Term, Request: m.Request, Index: m.Index, LogTerm: m.LogTerm, Size: uint64(len(m.Snapshot.Data))}, Data: m.Snapshot.Data}
		ack, _, err := transfer.Step(p, time.Now())
		require.Error(t, err)
		require.Nil(t, ack)
		require.Equal(t, hard, follower.hard)
		require.Equal(t, hint, follower.termHint)
		require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
		transfer.Close()
	}
	// 合法配置也不能越过额度，完整申请发生在业务缓冲创建之前。
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{MaxSnapshotBytes: 1})
	require.NoError(t, err)
	transfer, err := NewRaftSnapshotTransfer(follower, budget)
	require.NoError(t, err)
	defer transfer.Close()
	digest, err := snapshotTransferDigest(*base.Snapshot)
	require.NoError(t, err)
	p := SnapshotPacket{Type: SnapshotChunk, ID: SnapshotTransferID{Cluster: base.Cluster, Session: [16]byte{1}, Digest: digest, From: base.From, To: base.To, Term: base.Term, Request: base.Request, Index: base.Index, LogTerm: base.LogTerm, Size: uint64(len(base.Snapshot.Data))}, Data: base.Snapshot.Data}
	_, _, err = transfer.Step(p, time.Now())
	require.ErrorIs(t, err, ErrSnapshotTransferCapacity)
	require.Nil(t, transfer.incoming)
	require.Nil(t, follower.configuration)
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}

func TestRaftConfigurationSnapshotCatchup_DriverAcceptsRegisteredSender(t *testing.T) {
	network := configurationSnapshotNetwork(t, false, 0)
	out, err := network.nodes[4].SendSnapshot(3)
	require.NoError(t, err)
	snapshot := out[0].Snapshot
	for _, from := range []uint64{2, 4} {
		driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1, 2, 3}, []uint64{4, 5})
		close(gate.resume)
		before := driver.node.hard
		ctx.sender = &proposalRouteRef{id: from}
		driver.opts.Routes[from] = ctx.sender
		// 已登记成员的配置块与原 Learner 的普通块均交由同一传输器校验。
		body, _, err := splitRaftSnapshot(*snapshot)
		require.NoError(t, err)
		progress := *network.nodes[4].configuration
		progress.stable.GroupID = driver.node.config.GroupID
		data := append(raftSnapshotPrefix(snapshot.Index, snapshot.Term, encodeRaftCheckpointConfiguration(&progress)), body...)
		if from == 4 {
			data = body
		}
		digest, err := snapshotTransferDigest(RaftSnapshot{Index: snapshot.Index, Term: snapshot.Term, Data: data})
		require.NoError(t, err)
		require.True(t, driver.node.acceptSnapshotConfiguration(RaftSnapshot{Index: snapshot.Index, Term: snapshot.Term, Data: data}))
		p := SnapshotPacket{Type: SnapshotChunk, ID: SnapshotTransferID{Cluster: driver.node.cluster, Session: [16]byte{1}, Digest: digest, From: from, To: 1, Term: 99, Request: 1, Index: snapshot.Index, LogTerm: snapshot.Term, Size: uint64(len(data))}, Data: data}
		complete := RaftSnapshot{Index: snapshot.Index, Term: snapshot.Term, Data: data}
		require.True(t, driver.node.validMessage(RaftMessage{Cluster: p.ID.Cluster, Type: RaftSnapshotRequest, From: from, To: 1, Term: 99, Request: 1, Index: snapshot.Index, LogTerm: snapshot.Term, Snapshot: &complete}), "公共限制须用核心可接纳的消息验证")
		wire, err := EncodeSnapshotPacket(p)
		require.NoError(t, err)
		driver.receive(ctx, wire, time.Now())
		require.EqualValues(t, 99, driver.node.hard.Term)
		require.Greater(t, driver.node.hard.Commit, before.Commit)
		require.Equal(t, snapshot.Index, driver.node.hard.Commit)
		driver.apply(ctx)
		require.Equal(t, snapshot.Index, driver.applied)
		if from == 2 {
			require.Equal(t, progress.stable.Version, driver.node.configurationVersion())
		} else {
			require.Nil(t, driver.node.configuration)
		}
		response := operationReply(t, ctx).(*RaftWire)
		ack, err := DecodeSnapshotPacket(response.Data)
		require.NoError(t, err)
		require.True(t, ack.Done)
		require.False(t, ack.Reject)
	}
}

func TestRaftConfigurationSnapshotCatchup_RejectsRollback(t *testing.T) {
	for _, joint := range []bool{false, true} {
		network := configurationSnapshotNetwork(t, joint, 0)
		out, err := network.nodes[4].SendSnapshot(3)
		require.NoError(t, err)
		node := network.nodes[3]
		_, err = node.Step(out[0])
		require.NoError(t, err)
		for _, kind := range []string{"plain", "older", "conflict", "withdraw-joint"} {
			if kind == "withdraw-joint" && !joint {
				continue
			}
			t.Run(fmt.Sprintf("joint=%t/%s", joint, kind), func(t *testing.T) {
				snapshot := remoteSnapshot(node.hard.Commit+1, node.hard.Term)
				progress := *node.configuration
				switch kind {
				case "older":
					progress = raftConfigurationProgress{stable: node.config}
					progress.stable.Version = 2
					progress.stable.Voters, progress.stable.Learners = []uint64{1, 4, 5}, []uint64{2, 3}
					if joint {
						progress.stable.Version = 1
						progress.stable.Voters = []uint64{1, 2, 3}
						progress.stable.Learners = []uint64{4, 5}
						data, err := encodeRaftConfigurationChange(progress.stable, []uint64{1, 4, 5}, []uint64{2, 3})
						require.NoError(t, err)
						progress.pending, err = decodeRaftConfigurationChange(data)
						require.NoError(t, err)
						progress.jointIndex = 2
					}
				case "conflict":
					progress.stable.Voters, progress.stable.Learners = []uint64{1, 2, 4}, []uint64{3, 5}
					progress.jointIndex, progress.finalIndex = 0, 0
				case "withdraw-joint":
					progress.jointIndex, progress.finalIndex = 0, 0
				}
				if kind != "plain" {
					snapshot.Data = append(raftSnapshotPrefix(snapshot.Index, snapshot.Term, encodeRaftCheckpointConfiguration(&progress)), snapshot.Data...)
				}
				message := out[0]
				message.Term, message.Index, message.LogTerm, message.Snapshot = 99, snapshot.Index, snapshot.Term, &snapshot
				require.True(t, validRaftMessage(message))
				hard, current, hint := node.hard, node.configuration, node.termHint
				reply, err := node.Step(message)
				require.ErrorIs(t, err, ErrInvalidRaftMessage)
				require.Empty(t, reply)
				budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
				require.NoError(t, err)
				transfer, err := NewRaftSnapshotTransfer(node, budget)
				require.NoError(t, err)
				frame, _, err := transfer.Step(configurationSnapshotPacket(t, message), time.Now())
				require.ErrorIs(t, err, ErrInvalidRaftMessage)
				require.Nil(t, frame)
				require.Equal(t, hard, node.hard)
				require.Same(t, current, node.configuration)
				require.Equal(t, hint, node.termHint)
				require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
				transfer.Close()
			})
		}
	}
}

func TestRaftConfigurationSnapshotCatchup_RemovedSession(t *testing.T) {
	network := configurationSnapshotNetwork(t, false, 1)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	sender, err := NewRaftSnapshotTransfer(network.nodes[4], budget)
	require.NoError(t, err)
	defer sender.Close()
	// 接收端的配置切换独立于下方发送端网络，分别验证两种会话失效边界。
	disk := &memoryRaftStorage{config: network.nodes[3].config, state: network.disks[3].state}
	follower, err := newRaftNode(disk)
	require.NoError(t, err)
	receiver, err := NewRaftSnapshotTransfer(follower, budget)
	require.NoError(t, err)
	defer receiver.Close()
	now := time.Now()
	frame, err := sender.Send(3, now)
	require.NoError(t, err)
	packet := decodeTransferFrame(t, frame)
	packet.Data = bytes.Clone(packet.Data)
	ack, _, err := receiver.Step(packet, now)
	require.NoError(t, err)
	ack.Release()
	require.NotNil(t, receiver.incoming)
	// 同任期合法日志发布了移除发送方的配置，旧会话不能继续占用接收额度。
	node := receiver.node
	change, err := encodeRaftConfigurationChange(node.config, []uint64{1, 2, 3}, []uint64{5})
	require.NoError(t, err)
	_, err = node.Step(RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 1, To: 3, Term: node.hard.Term, Request: 99, Index: 1, LogTerm: 1, Commit: 3,
		Entries: []RaftEntry{{Index: 2, Term: node.hard.Term, Type: RaftEntryConfiguration, Data: change}, {Index: 3, Term: node.hard.Term, Type: RaftEntryConfigurationFinal, Data: change}}})
	require.NoError(t, err)
	require.False(t, node.member(4))
	require.NoError(t, receiver.Expire(now))
	require.Nil(t, receiver.incoming)
	hard := node.hard
	packet.ID.Term = 99
	_, _, err = receiver.Step(packet, now)
	require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
	require.Equal(t, hard, node.hard)
	// 发送端也在新配置移除目标后释放会话；仍在写出的帧只能由写出方释放。
	leader := sender.node
	_, out, err := leader.proposeConfiguration([]uint64{2, 4, 5}, []uint64{1})
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	require.NoError(t, sender.Expire(now))
	require.Empty(t, sender.outgoing)
	require.Zero(t, budget.Usage().Sessions)
	require.Positive(t, budget.Usage().InFlightBytes)
	frame.Release()
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}

func TestRaftConfigurationSnapshotCatchup_ProcessHelper(t *testing.T) {
	path := os.Getenv("VIVID_CONFIGURATION_SNAPSHOT_CRASH_PATH")
	if path == "" {
		return
	}
	network := configurationSnapshotNetwork(t, false, 0)
	out, err := network.nodes[4].SendSnapshot(3)
	require.NoError(t, err)
	storage, err := CreateRaftStorage(path, network.nodes[3].config)
	require.NoError(t, err)
	wrapped := &configurationSnapshotStageStorage{RaftStorage: storage, hook: func(stage string) error {
		if stage == os.Getenv("VIVID_CONFIGURATION_SNAPSHOT_CRASH_STAGE") {
			fmt.Println("ready")
			<-time.After(time.Minute)
		}
		return nil
	}}
	node, err := newRaftNode(wrapped)
	require.NoError(t, err)
	_, err = node.Step(out[0])
	t.Fatal("helper was not terminated", err)
}

func TestRaftConfigurationSnapshotCatchup_ProcessCrash(t *testing.T) {
	network := configurationSnapshotNetwork(t, false, 0)
	out, err := network.nodes[4].SendSnapshot(3)
	require.NoError(t, err)
	for _, stage := range []string{"snapshot", "candidate", "closed", "published", "installed"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crash.wal")
			command := exec.Command(os.Args[0], "-test.run=^TestRaftConfigurationSnapshotCatchup_ProcessHelper$", "-test.timeout=30s")
			command.Env = append(os.Environ(), "VIVID_CONFIGURATION_SNAPSHOT_CRASH_PATH="+path, "VIVID_CONFIGURATION_SNAPSHOT_CRASH_STAGE="+stage)
			stdout, err := command.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, command.Start())
			t.Cleanup(func() {
				if command.ProcessState == nil {
					command.Process.Kill()
					command.Wait()
				}
			})
			ready := make(chan string, 1)
			go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); ready <- line }()
			select {
			case line := <-ready:
				require.Equal(t, "ready\n", line)
			case <-time.After(10 * time.Second):
				t.Fatal("helper did not reach snapshot stage")
			}
			require.NoError(t, command.Process.Kill())
			require.Error(t, command.Wait())
			storage, err := OpenRaftStorage(path, network.nodes[3].config)
			require.NoError(t, err)
			defer storage.Close()
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			if stage == "published" || stage == "installed" {
				require.Equal(t, network.nodes[4].quorum(), node.quorum())
				require.Equal(t, out[0].Index, node.hard.Commit)
			} else {
				require.Nil(t, node.configuration)
				require.Zero(t, node.hard.Commit)
			}
			reply, err := node.Step(out[0])
			require.NoError(t, err)
			require.Len(t, reply, 1)
			require.Equal(t, network.nodes[4].quorum(), node.quorum())
		})
	}
}
