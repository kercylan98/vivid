package actor

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type raftRuntimeLink struct {
	front, back net.Conn
	from, to    uint64
	done        chan struct{}
	closeOnce   sync.Once
}

// 仅角色禁选验证使用快速竞选窗口，避免把实盘集成测试的正常 I/O 抖动当作网络故障。
func tuneFastRaftRuntime(options *clusterstore.RaftActorOptions) {
	options.ElectionMin, options.ElectionMax = 200*time.Millisecond, 400*time.Millisecond
}

func (l *raftRuntimeLink) close() {
	l.closeOnce.Do(func() {
		close(l.done)
		_ = l.front.Close()
		_ = l.back.Close()
	})
}

type raftRuntimeNetwork struct {
	mu                  sync.Mutex
	addresses           map[string]uint64
	isolated            map[uint64]bool
	links               map[*raftRuntimeLink]bool
	generation          uint64
	closed              bool
	rejected            int
	wg                  sync.WaitGroup
	listeners           []net.Listener
	systems             map[uint64]*System
	refs                map[uint64]vivid.ActorRef
	paths               map[uint64]string
	backends            map[uint64]string
	backendReservations map[uint64]net.Listener
	budgets             map[uint64]*clusterstore.SnapshotTransferBudget
	config              clusterstore.RaftConfig
	tuneRaft            func(*clusterstore.RaftActorOptions)
	configureSystem     func(uint64, *System)
	traces              map[uint64]*raftRuntimeTrace
	faults              map[raftRuntimeDirection]*raftRuntimeFaultState
	delayed             chan struct{}
}

// raftRuntimeTrace 只在测试中记录消息线程进展，区分未到期投递、邮箱阻塞和持久化等待。
type raftRuntimeTrace struct {
	actor           vivid.Actor
	mu              sync.Mutex
	messages, ticks uint64
	lastMessage     string
	lastAt          time.Time
	handling        bool
}

func (p *raftRuntimeTrace) OnReceive(ctx vivid.ActorContext) {
	name := "<nil>"
	if kind := reflect.TypeOf(ctx.Message()); kind != nil {
		name = kind.String()
	}
	p.mu.Lock()
	p.messages++
	if name == "clusterstore.raftActorTick" {
		p.ticks++
	}
	p.lastMessage, p.lastAt, p.handling = name, time.Now(), true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.handling = false; p.mu.Unlock() }()
	p.actor.OnReceive(ctx)
}

func (n *raftRuntimeNetwork) logProgress(t *testing.T, ids []uint64) {
	t.Helper()
	for _, id := range ids {
		if p := n.traces[id]; p != nil {
			p.mu.Lock()
			t.Logf("Raft node=%d messages=%d ticks=%d last=%s lastAgo=%v handling=%v", id, p.messages, p.ticks, p.lastMessage, time.Since(p.lastAt), p.handling)
			p.mu.Unlock()
		}
		if value, exists := n.systems[id].actorContexts.Load(n.refs[id].GetPath()); exists {
			if ctx, ok := value.(*Context); ok {
				scheduler := ctx.scheduler.Load()
				if scheduler == nil {
					t.Logf("Raft node=%d scheduler unavailable", id)
					continue
				}
				if scheduler.mu.TryLock() {
					task := scheduler.tasks["raft-tick"]
					t.Logf("Raft node=%d schedulerClosed=%v tasks=%d tickRegistered=%v", id, scheduler.closed, len(scheduler.tasks), task != nil)
					scheduler.mu.Unlock()
				} else {
					t.Logf("Raft node=%d scheduler lock busy", id)
				}
			}
		}
	}
	buffer := make([]byte, 1<<20)
	size := runtime.Stack(buffer, true)
	t.Logf("Raft wait failure: GOMAXPROCS=%d goroutines=%d stacksTruncated=%v", runtime.GOMAXPROCS(0), runtime.NumGoroutine(), size == len(buffer))
	for _, stack := range strings.Split(string(buffer[:size]), "\n\n") {
		if strings.Contains(stack, "/internal/actor") || strings.Contains(stack, "/internal/scheduler") || strings.Contains(stack, "/internal/clusterstore") || strings.Contains(stack, "/internal/mailbox") || strings.Contains(stack, "/internal/remoting") {
			t.Log(stack)
		}
	}
}

func (n *raftRuntimeNetwork) partition(ids ...uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.generation++
	clear(n.isolated)
	for _, id := range ids {
		n.isolated[id] = true
	}
	for link := range n.links {
		if n.isolated[link.from] || n.isolated[link.to] {
			link.close()
		}
	}
}

func (n *raftRuntimeNetwork) proxy(listener net.Listener, backend string, id uint64) {
	defer n.wg.Done()
	for {
		front, err := listener.Accept()
		if err != nil {
			return
		}
		n.wg.Add(1)
		go n.forward(front, backend, id)
	}
}

func (n *raftRuntimeNetwork) forward(front net.Conn, backend string, id uint64) {
	defer n.wg.Done()
	defer front.Close()
	_ = front.SetReadDeadline(time.Now().Add(time.Second))
	frame, err := remoting.ReadFrame(front, nil, remoting.FrameReadLimits{MaxDataLen: 1024})
	if err != nil || frame.Type != remoting.FrameCtrlHandshake {
		return
	}
	_ = front.SetReadDeadline(time.Time{})
	n.mu.Lock()
	from, generation := n.addresses[string(frame.Data)], n.generation
	blocked := n.closed || from == 0 || n.isolated[from] || n.isolated[id] || n.rejectFaultConnectionLocked(from, id)
	if blocked {
		n.rejected++
	}
	n.mu.Unlock()
	if blocked {
		return
	}
	back, err := net.DialTimeout("tcp", backend, time.Second)
	if err != nil {
		return
	}
	defer back.Close()
	link := &raftRuntimeLink{front: front, back: back, from: from, to: id, done: make(chan struct{})}
	n.mu.Lock()
	if n.closed || generation != n.generation || n.isolated[from] || n.isolated[id] {
		n.mu.Unlock()
		return
	}
	n.links[link] = true
	faulted := len(n.faults) != 0
	n.mu.Unlock()
	defer link.close()
	defer func() { n.mu.Lock(); delete(n.links, link); n.mu.Unlock() }()
	if _, err := frame.WriteTo(back); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		if faulted {
			n.forwardFaultFrames(link, back, front, from, id)
		} else {
			_, _ = io.Copy(back, front)
		}
		link.close()
		close(done)
	}()
	if faulted {
		n.forwardFaultFrames(link, front, back, id, from)
	} else {
		_, _ = io.Copy(front, back)
	}
	link.close()
	<-done
}

func newRaftRuntimeNetwork(t *testing.T, isolated bool, prepare func(uint64, string), options ...vivid.ActorSystemOption) *raftRuntimeNetwork {
	t.Helper()
	return newRaftRuntimeConfiguration(t, isolated, prepare, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, options...)
}

func newRaftRuntimeConfiguration(t *testing.T, isolated bool, prepare func(uint64, string), config clusterstore.RaftConfig, options ...vivid.ActorSystemOption) *raftRuntimeNetwork {
	return newRaftRuntimeConfigurationAnchored(t, isolated, prepare, config, false, options...)
}

func newRaftRuntimeConfigurationAnchored(t *testing.T, isolated bool, prepare func(uint64, string), config clusterstore.RaftConfig, anchored bool, options ...vivid.ActorSystemOption) *raftRuntimeNetwork {
	return newRaftRuntimeConfigurationTuned(t, isolated, prepare, config, anchored, nil, options...)
}

func newRaftRuntimeConfigurationTuned(t *testing.T, isolated bool, prepare func(uint64, string), config clusterstore.RaftConfig, anchored bool, tune func(*clusterstore.RaftActorOptions), options ...vivid.ActorSystemOption) *raftRuntimeNetwork {
	return newRaftRuntimeConfigurationWithSystem(t, isolated, prepare, config, anchored, tune, nil, options...)
}

func newRaftRuntimeConfigurationWithSystem(t *testing.T, isolated bool, prepare func(uint64, string), config clusterstore.RaftConfig, anchored bool, tune func(*clusterstore.RaftActorOptions), configure func(uint64, *System), options ...vivid.ActorSystemOption) *raftRuntimeNetwork {
	t.Helper()
	n := &raftRuntimeNetwork{addresses: make(map[string]uint64), isolated: make(map[uint64]bool), links: make(map[*raftRuntimeLink]bool), systems: make(map[uint64]*System), refs: make(map[uint64]vivid.ActorRef), paths: make(map[uint64]string), backends: make(map[uint64]string), backendReservations: make(map[uint64]net.Listener), budgets: make(map[uint64]*clusterstore.SnapshotTransferBudget)}
	t.Cleanup(func() {
		for _, listener := range n.backendReservations {
			_ = listener.Close()
		}
	})
	n.config = config
	n.tuneRaft = tune
	n.configureSystem = configure
	count := uint64(len(config.Voters) + len(config.Learners))
	for id := uint64(1); id <= count; id++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		n.listeners = append(n.listeners, listener)
		n.addresses[listener.Addr().String()] = id
		n.refs[id], err = NewRef(listener.Addr().String(), "/raft")
		require.NoError(t, err)
		// 保留后端端口直到启动本节点，避免后续代理监听重复分配尚未启动的后端地址。
		backend, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		n.backendReservations[id] = backend
		n.backends[id] = backend.Addr().String()
		n.paths[id] = filepath.Join(t.TempDir(), "node.wal")
		if isolated {
			n.isolated[id] = true
		}
		if prepare != nil {
			prepare(id, n.paths[id])
		}
	}
	if anchored {
		for id := uint64(1); id <= count; id++ {
			n.config.Registration = append(n.config.Registration, clusterstore.RegisteredMember{ID: id, Address: n.refs[id].GetAddress()})
		}
	}
	t.Cleanup(func() {
		n.partition()
		for _, system := range n.systems {
			require.NoError(t, system.Stop(3*time.Second))
		}
		n.mu.Lock()
		n.closed = true
		for link := range n.links {
			link.close()
		}
		n.mu.Unlock()
		for _, listener := range n.listeners {
			_ = listener.Close()
		}
		n.wg.Wait()
	})
	for i, listener := range n.listeners {
		id := uint64(i + 1)
		n.wg.Add(1)
		go n.proxy(listener, n.backends[id], id)
	}
	for id := uint64(1); id <= count; id++ {
		n.start(t, id, prepare == nil, options...)
	}
	return n
}

func (n *raftRuntimeNetwork) start(t *testing.T, id uint64, create bool, options ...vivid.ActorSystemOption) {
	t.Helper()
	system := NewSystem(append([]vivid.ActorSystemOption{
		vivid.WithActorSystemRemoting(n.backends[id], n.refs[id].GetAddress()),
		vivid.WithActorSystemRemotingOption(vivid.WithActorSystemRemotingReconnect(2, 20*time.Millisecond, 40*time.Millisecond, 2, false)),
		vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))),
	}, options...)...)
	if n.configureSystem != nil {
		n.configureSystem(id, system)
	}
	if listener := n.backendReservations[id]; listener != nil {
		require.NoError(t, listener.Close())
		delete(n.backendReservations, id)
	}
	require.NoError(t, system.Start())
	n.systems[id] = system
	budget, err := clusterstore.NewSnapshotTransferBudget(clusterstore.SnapshotTransferLimits{})
	require.NoError(t, err)
	n.budgets[id] = budget
	config := n.config
	config.NodeID = id
	raftOptions := clusterstore.RaftActorOptions{
		Path: n.paths[id], Config: config, Create: create, Routes: n.refs,
		// 真实 TCP、WAL Sync 与指针检查共用运行资源，竞选等待须容纳无故障时的调度及落盘抖动。
		HeartbeatInterval: 20 * time.Millisecond, ElectionMin: time.Second, ElectionMax: 2 * time.Second, SnapshotBudget: budget,
	}
	if n.tuneRaft != nil {
		n.tuneRaft(&raftOptions)
	}
	driver, err := clusterstore.NewRaftActor(raftOptions)
	require.NoError(t, err)
	if n.traces == nil {
		n.traces = make(map[uint64]*raftRuntimeTrace)
	}
	trace := &raftRuntimeTrace{actor: driver}
	n.traces[id] = trace
	ref, err := system.ActorOf(trace, vivid.WithActorName("raft"))
	require.NoError(t, err)
	require.True(t, n.refs[id].Equals(ref))
	n.refs[id] = ref
}

func (n *raftRuntimeNetwork) status(t *testing.T, id uint64) clusterstore.RaftRuntimeStatus {
	t.Helper()
	result, err := n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
	require.NoError(t, err)
	status := result.(clusterstore.RaftRuntimeStatus)
	require.NoError(t, status.Err)
	require.LessOrEqual(t, status.PendingBytes, uint64(16<<20))
	return status
}

func (n *raftRuntimeNetwork) leader(t *testing.T, ids ...uint64) uint64 {
	t.Helper()
	var leader uint64
	if !assert.EventuallyWithT(t, func(check *assert.CollectT) {
		leader = 0
		statuses := make(map[uint64]clusterstore.RaftRuntimeStatus, len(ids))
		for _, id := range ids {
			result, err := n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
			if !assert.NoError(check, err, "节点 %d 状态查询失败", id) {
				return
			}
			status := result.(clusterstore.RaftRuntimeStatus)
			statuses[id] = status
			if !assert.NoError(check, status.Err, "节点 %d 状态异常: %+v", id, status) {
				return
			}
			if status.Role == clusterstore.RaftLeader {
				if !assert.Zero(check, leader, "同一观察轮出现多个 Leader: %+v", statuses) {
					return
				}
				leader = id
			}
		}
		if !assert.NotZero(check, leader, "未观察到 Leader: %+v", statuses) {
			return
		}
		// 当选状态可能早于本任空操作提交；先确认一次多数派读取，再开始后续业务场景。
		result, err := n.systems[leader].Ask(n.refs[leader], clusterstore.RaftRuntimeGet{Key: "runtime-ready", Timeout: 500 * time.Millisecond}, time.Second).Result()
		if assert.NoError(check, err, "Leader %d 多数派读取请求失败: %+v", leader, statuses) {
			assert.NoError(check, result.(clusterstore.RaftRuntimeRecord).Err, "Leader %d 多数派未就绪: %+v", leader, statuses)
		}
	}, 8*time.Second, 20*time.Millisecond) {
		n.logProgress(t, ids)
		t.FailNow()
	}
	return leader
}

func (n *raftRuntimeNetwork) propose(t *testing.T, id uint64, value string) uint64 {
	t.Helper()
	return n.command(t, id, clusterstore.Command{Operation: clusterstore.Put, Key: value, Value: []byte(value)})
}

func (n *raftRuntimeNetwork) command(t *testing.T, id uint64, command clusterstore.Command) uint64 {
	t.Helper()
	executed := n.execute(t, id, command)
	require.NoError(t, executed.Err)
	require.NoError(t, executed.Result.Err)
	return executed.Index
}

func (n *raftRuntimeNetwork) get(t *testing.T, id uint64, key string) clusterstore.RaftRuntimeRecord {
	t.Helper()
	result, err := n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeLocalGet{Key: key}, time.Second).Result()
	require.NoError(t, err)
	record := result.(clusterstore.RaftRuntimeRecord)
	require.NoError(t, record.Err)
	return record
}

func (n *raftRuntimeNetwork) committed(t *testing.T, index uint64, ids ...uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, id := range ids {
			status := n.status(t, id)
			if status.Commit < index || status.Applied < index {
				return false
			}
		}
		return true
	}, 8*time.Second, 20*time.Millisecond)
}

func TestSystem_RaftRuntimePartitionRecovery(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	old := n.leader(t, 1, 2, 3)
	index := n.propose(t, old, "first")
	n.committed(t, index, 1, 2, 3)
	n.partition(old)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			majority = append(majority, id)
		}
	}
	next := n.leader(t, majority...)
	result, err := n.systems[old].Ask(n.refs[old], clusterstore.RaftRuntimeExecute{
		Command: clusterstore.Command{Operation: clusterstore.Put, Key: "minority-uncommitted", Value: []byte("minority-uncommitted")}, Timeout: 40 * time.Millisecond,
	}, time.Second).Result()
	require.NoError(t, err)
	minority := result.(clusterstore.RaftRuntimeExecution)
	require.ErrorIs(t, minority.Err, clusterstore.ErrRaftOutcomeUnknown)
	require.Less(t, n.status(t, old).Commit, minority.Index, "旧 Leader 的本地接纳不能冒充多数派提交")
	require.False(t, n.get(t, old, "minority-uncommitted").Exists, "未提交后缀不能进入本地状态机")
	index = n.propose(t, next, "majority")
	n.committed(t, index, majority...)
	n.partition()
	n.committed(t, index, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		result, err := n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeLocalLog{}, time.Second).Result()
		require.NoError(t, err)
		log := result.(clusterstore.RaftRuntimeLog)
		require.NoError(t, log.Err)
		var values []string
		for _, entry := range log.Entries {
			if len(entry.Data) != 0 {
				command, err := clusterstore.DecodeCommand(entry.Data)
				require.NoError(t, err)
				values = append(values, string(command.Value))
			}
		}
		require.Equal(t, []string{"first", "majority"}, values)
	}
	for id, system := range n.systems {
		require.NoError(t, system.Stop(3*time.Second))
		delete(n.systems, id)
	}
	for id := uint64(1); id <= 3; id++ {
		n.start(t, id, false)
	}
	_ = n.leader(t, 1, 2, 3)
	n.committed(t, index, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		require.True(t, n.get(t, id, "first").Exists)
		require.Equal(t, []byte("majority"), n.get(t, id, "majority").Value)
		require.False(t, n.get(t, id, "minority-uncommitted").Exists)
	}
}

func TestSystem_RaftRuntimeIsolatedBootstrap(t *testing.T) {
	n := newRaftRuntimeNetwork(t, true, nil)
	require.Eventually(t, func() bool {
		for id := uint64(1); id <= 3; id++ {
			status := n.status(t, id)
			if status.Term < 2 || status.Role == clusterstore.RaftLeader || status.Commit != 0 {
				return false
			}
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.rejected > 0
	}, 5*time.Second, 20*time.Millisecond)
	n.partition()
	leader := n.leader(t, 1, 2, 3)
	index := n.propose(t, leader, "after-recovery")
	n.committed(t, index, 1, 2, 3)
}

func TestSystem_RaftRuntimeLargeSnapshot(t *testing.T) {
	t.Run("voter", func(t *testing.T) { testRaftRuntimeLargeSnapshot(t, false) })
	t.Run("learner", func(t *testing.T) { testRaftRuntimeLargeSnapshot(t, true) })
}

func testRaftRuntimeLargeSnapshot(t *testing.T, learner bool) {
	config := clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}
	if learner {
		config.Voters, config.Learners = []uint64{1, 2}, []uint64{3}
	}
	n := newRaftRuntimeConfiguration(t, false, func(id uint64, path string) {
		config := config
		config.NodeID = id
		storage, err := clusterstore.CreateRaftStorage(path, config)
		require.NoError(t, err)
		defer storage.Close()
		if id == 3 {
			return
		}
		var store clusterstore.Store
		var entries []clusterstore.RaftEntry
		for i := uint64(1); i <= 6; i++ {
			command := clusterstore.Command{}
			if i > 1 {
				command = clusterstore.Command{Operation: clusterstore.Put, Key: fmt.Sprint(i), Value: bytes.Repeat([]byte{byte(i)}, 1<<20)}
			}
			_, err := store.Apply(i, command)
			require.NoError(t, err)
			entries = append(entries, clusterstore.RaftEntry{Index: i, Term: 1})
		}
		require.NoError(t, storage.Save(clusterstore.RaftUpdate{HardState: clusterstore.RaftHardState{Term: 1, Vote: 1, Commit: 6}, Entries: entries}))
		require.NoError(t, storage.Compact(store.Snapshot()))
	}, config)
	leader := n.leader(t, 1, 2)
	index := n.propose(t, leader, "snapshot-suffix")
	n.committed(t, index, 1, 2, 3)
	require.EqualValues(t, 6, n.status(t, 3).BaseIndex)
	require.Equal(t, learner, n.status(t, 3).Learner)
	result, err := n.systems[3].Ask(n.refs[3], clusterstore.RaftRuntimeLocalLog{}, time.Second).Result()
	require.NoError(t, err)
	log := result.(clusterstore.RaftRuntimeLog)
	require.NoError(t, log.Err)
	require.NotNil(t, log.Snapshot)
	require.Greater(t, len(log.Snapshot.Data), 4<<20)
	state, err := clusterstore.Restore(log.Snapshot.Data)
	require.NoError(t, err)
	for i := uint64(2); i <= 6; i++ {
		record, exists := state.Get(fmt.Sprint(i))
		require.True(t, exists)
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, 1<<20), record.Value)
		require.Equal(t, record, n.get(t, 3, fmt.Sprint(i)).Record)
	}
	require.Equal(t, []byte("snapshot-suffix"), n.get(t, 3, "snapshot-suffix").Value)
	require.Eventually(t, func() bool {
		for _, budget := range n.budgets {
			if budget.Usage() != (clusterstore.SnapshotTransferUsage{}) {
				return false
			}
		}
		return true
	}, 3*time.Second, 20*time.Millisecond)
}

func TestSystem_RaftRuntimeCoordinationState(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	before := n.status(t, leader)
	for _, command := range []clusterstore.Command{{}, {Operation: clusterstore.Put}} {
		result, err := n.systems[leader].Ask(n.refs[leader], clusterstore.RaftRuntimeExecute{Command: command}, time.Second).Result()
		require.NoError(t, err)
		require.ErrorIs(t, result.(clusterstore.RaftRuntimeExecution).Err, clusterstore.ErrInvalidCommand)
		require.Zero(t, result.(clusterstore.RaftRuntimeExecution).Index)
	}
	require.Equal(t, before.LastIndex, n.status(t, leader).LastIndex, "非法命令不能进入 WAL")
	first := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "owner", Value: []byte("node-a")})
	conflict := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "owner", Value: []byte("node-b")})
	n.committed(t, conflict, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		record := n.get(t, id, "owner")
		require.True(t, record.Exists)
		require.Equal(t, clusterstore.Record{Value: []byte("node-a"), Revision: first}, record.Record)
		record.Value[0] = 'x'
		require.Equal(t, []byte("node-a"), n.get(t, id, "owner").Value)
	}
	deleted := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Delete, Key: "owner", ExpectedRevision: first})
	n.committed(t, deleted, 1, 2, 3)
	require.False(t, n.get(t, leader, "owner").Exists)
	recreated := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "owner", Value: []byte("node-c")})
	stale := n.command(t, leader, clusterstore.Command{Operation: clusterstore.Delete, Key: "owner", ExpectedRevision: first})
	n.committed(t, stale, 1, 2, 3)
	result, err := n.systems[leader].Ask(n.refs[leader], clusterstore.RaftRuntimeCompact{}, time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeResult).Err)
	require.GreaterOrEqual(t, n.status(t, leader).BaseIndex, stale)
	for id, system := range n.systems {
		require.NoError(t, system.Stop(3*time.Second))
		delete(n.systems, id)
	}
	for id := uint64(1); id <= 3; id++ {
		n.start(t, id, false)
	}
	_ = n.leader(t, 1, 2, 3)
	n.committed(t, stale, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		require.Equal(t, clusterstore.Record{Value: []byte("node-c"), Revision: recreated}, n.get(t, id, "owner").Record)
	}
}

func TestSystem_RaftRuntimeInvalidCommittedCommand(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, func(id uint64, path string) {
		storage, err := clusterstore.CreateRaftStorage(path, clusterstore.RaftConfig{GroupID: "runtime", NodeID: id, Voters: []uint64{1, 2, 3}})
		require.NoError(t, err)
		defer storage.Close()
		require.NoError(t, storage.Save(clusterstore.RaftUpdate{
			HardState: clusterstore.RaftHardState{Term: 1, Vote: 1, Commit: 1},
			Entries:   []clusterstore.RaftEntry{{Index: 1, Term: 1, Data: []byte("invalid")}},
		}))
	})
	for id := uint64(1); id <= 3; id++ {
		result, err := n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
		require.NoError(t, err)
		status := result.(clusterstore.RaftRuntimeStatus)
		require.ErrorIs(t, status.Err, clusterstore.ErrInvalidCommand)
		require.EqualValues(t, 1, status.Commit)
		require.Zero(t, status.Applied)
		result, err = n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeLocalGet{Key: "owner"}, time.Second).Result()
		require.NoError(t, err)
		require.ErrorIs(t, result.(clusterstore.RaftRuntimeRecord).Err, clusterstore.ErrInvalidCommand)
		// 应用失败已关闭 WAL；Actor 仍保留可查询的诊断，不再参与共识。
		storage, err := clusterstore.OpenRaftStorage(n.paths[id], clusterstore.RaftConfig{GroupID: "runtime", NodeID: id, Voters: []uint64{1, 2, 3}})
		require.NoError(t, err)
		require.NoError(t, storage.Close())
	}
}
