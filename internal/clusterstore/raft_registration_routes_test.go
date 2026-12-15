package clusterstore

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type registrationRouteRef struct {
	address, path string
	virtual       bool
}

func (r *registrationRouteRef) GetAddress() string           { return r.address }
func (r *registrationRouteRef) GetPath() string              { return r.path }
func (r *registrationRouteRef) IsVirtual() bool              { return r.virtual }
func (r *registrationRouteRef) String() string               { return r.address + ":" + r.path }
func (r *registrationRouteRef) Clone() vivid.ActorRef        { copy := *r; return &copy }
func (r *registrationRouteRef) ToActorRefs() vivid.ActorRefs { return vivid.ActorRefs{r} }
func (r *registrationRouteRef) Equals(other vivid.ActorRef) bool {
	return other != nil && r.address == other.GetAddress() && r.path == other.GetPath() && r.virtual == other.IsVirtual()
}

type registrationRouteSystem struct {
	*operationTestSystem
	create func(string, string) (vivid.ActorRef, error)
}

func (s *registrationRouteSystem) CreateRef(address, path string) (vivid.ActorRef, error) {
	return s.create(address, path)
}

func registrationRouteContext(ctx *operationTestContext, create func(string, string) (vivid.ActorRef, error)) *raftOperationContext {
	return &raftOperationContext{system: &registrationRouteSystem{operationTestSystem: ctx.system, create: create}, ref: ctx.self, sender: ctx.sender, scheduler: ctx.scheduler}
}

func configureRegistrationRoutes(t testing.TB, driver *RaftActor) *registrationRouteRef {
	t.Helper()
	local := &registrationRouteRef{address: "node-a:9101", path: "/raft"}
	driver.opts.Routes = map[uint64]vivid.ActorRef{1: local}
	driver.opts.Config.Registration = []RegisteredMember{{ID: 1, Address: local.address}}
	driver.node.config.Registration = append([]RegisteredMember(nil), driver.opts.Config.Registration...)
	command := memberRegistration(t, 0, driver.opts.Config.Registration...)
	driver.registration = command.Value
	return local
}

func TestRaftRegistrationRoutes_AtomicPublication(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	local := configureRegistrationRoutes(t, driver)
	created := 0
	captured := registrationRouteContext(ctx, func(address, path string) (vivid.ActorRef, error) {
		created++
		require.Len(t, driver.opts.Routes, 1, "完整候选表构造完之前保留原表")
		require.Zero(t, driver.registrationRevision)
		return &registrationRouteRef{address: address, path: path}, nil
	})
	command := memberRegistration(t, 0, driver.opts.Config.Registration[0], RegisteredMember{ID: 3, Address: "node-c:9103"}, RegisteredMember{ID: 4, Address: "[2001:db8::4]:9104"})
	initial := driver.registration
	driver.registration = nil // 固定业务提案的发布窗口，自动初始化另有独立测试。
	ctx.message = RaftRuntimeExecute{Command: command}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	driver.registration = initial
	require.Zero(t, created)
	require.Len(t, driver.opts.Routes, 1)
	require.Empty(t, driver.node.bootstrap)
	close(gate.resume)
	waitStorageSave(t, driver.operations.active.done)
	require.Zero(t, created, "Sync返回尚未交接，不能提前构造或发布引用")
	require.Empty(t, driver.node.bootstrap)
	operation := driver.operations.active
	// done 关闭后后台仍会读取上下文投递通知，收到通知后才能替换测试系统。
	select {
	case message := <-ctx.system.notifications:
		require.Same(t, operation, message)
	case <-time.After(3 * time.Second):
		t.Fatal("后台操作没有返回完成通知")
	}
	operation.context.system = captured.system
	ctx.message = operation
	driver.OnReceive(ctx)
	require.True(t, operationReply(t, ctx).(RaftRuntimeExecution).Result.Applied)
	require.Equal(t, 2, created)
	require.Len(t, driver.opts.Routes, 3)
	require.Same(t, local, driver.opts.Routes[1], "保留原引用及其传输缓存")
	require.Equal(t, "[2001:db8::4]:9104", driver.opts.Routes[4].GetAddress())
	require.Equal(t, "/raft", driver.opts.Routes[3].GetPath())
	require.EqualValues(t, 2, driver.registrationRevision)
	require.Equal(t, []uint64{3, 4}, driver.node.bootstrap)
	require.NotNil(t, driver.node.peers[3])
	driver.publishRegistration(captured)
	require.Equal(t, 2, created, "普通应用与重复通知不重复构造同版本引用")
	// 联络表拥有该编号仍不能授予成员资格，合法高任期包在观察任期之前拒绝。
	ctx.sender = driver.opts.Routes[3]
	message := RaftMessage{Cluster: driver.node.cluster, Type: RaftAppendRequest, From: 3, To: 1, Term: 9, Request: 1}
	require.True(t, driver.sender(ctx, 3))
	require.False(t, driver.node.validMessage(message))
	_, err := driver.node.Step(message)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.EqualValues(t, 1, driver.node.hard.Term)
	require.Zero(t, driver.node.termHint)
	require.False(t, driver.node.member(3))
	require.False(t, driver.node.supportsConfiguration([]uint64{1}, []uint64{3}))
}

func TestRaftRegistrationRoutes_FailureDoesNotPublishPartialTable(t *testing.T) {
	failure := errors.New("route construction failed")
	for _, tc := range []struct {
		name   string
		create func(string, string) (vivid.ActorRef, error)
		want   error
	}{
		{"error", func(string, string) (vivid.ActorRef, error) { return nil, failure }, failure},
		{"nil", func(string, string) (vivid.ActorRef, error) { return nil, nil }, ErrInvalidRaftConfig},
		{"address", func(_, path string) (vivid.ActorRef, error) {
			return &registrationRouteRef{address: "wrong:9104", path: path}, nil
		}, ErrInvalidRaftConfig},
		{"path", func(address, _ string) (vivid.ActorRef, error) {
			return &registrationRouteRef{address: address, path: "/wrong"}, nil
		}, ErrInvalidRaftConfig},
		{"virtual", func(address, path string) (vivid.ActorRef, error) {
			return &registrationRouteRef{address: address, path: path, virtual: true}, nil
		}, ErrInvalidRaftConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver, ctx, _, _ := newOperationDriver(t)
			local := configureRegistrationRoutes(t, driver)
			driver.registrationRevision = 1
			command := memberRegistration(t, 0, driver.opts.Config.Registration[0], RegisteredMember{ID: 3, Address: "node-c:9103"}, RegisteredMember{ID: 4, Address: "node-d:9104"})
			require.True(t, apply(t, driver.store, command).Applied)
			calls := 0
			captured := registrationRouteContext(ctx, func(address, path string) (vivid.ActorRef, error) {
				calls++
				if calls == 1 {
					return &registrationRouteRef{address: address, path: path}, nil
				}
				return tc.create(address, path)
			})
			driver.publishRegistration(captured)
			require.Equal(t, 2, calls)
			require.ErrorIs(t, driver.available(), tc.want)
			require.Len(t, driver.opts.Routes, 1)
			require.Same(t, local, driver.opts.Routes[1])
			require.EqualValues(t, 1, driver.registrationRevision)
		})
	}
}

func TestRaftRegistrationRoutes_RecoveryRebuildsFromCommittedWAL(t *testing.T) {
	config := RaftConfig{GroupID: "routes", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-a:9101"}}}
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	command := memberRegistration(t, 0, config.Registration[0], RegisteredMember{ID: 5, Address: "node-e:9105"})
	proposeCommand(t, node, command)
	store, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.NoError(t, node.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	local := &registrationRouteRef{address: "node-a:9101", path: "/raft"}
	driver, err := NewRaftActor(RaftActorOptions{Path: path, Config: config, Routes: map[uint64]vivid.ActorRef{1: local}})
	require.NoError(t, err)
	system := &operationTestSystem{ActorSystem: &raftEntryTestSystem{}, box: &operationTestMailbox{replies: make(chan vivid.Envelop, 32)}, notifications: make(chan vivid.Message, 32)}
	ctx := &operationTestContext{system: system, self: local, scheduler: new(electionTestScheduler)}
	created := 0
	captured := registrationRouteContext(ctx, func(address, path string) (vivid.ActorRef, error) {
		created++
		return &registrationRouteRef{address: address, path: path}, nil
	})
	for attempt := range 2 {
		// 同一驱动实例重建也不能信任上次运行期表，须从原始表和已提交快照恢复。
		driver.start(captured)
		require.NoError(t, driver.available(), fmt.Sprint(attempt))
		require.Equal(t, attempt+1, created)
		require.Len(t, driver.opts.Routes, 2)
		require.EqualValues(t, 2, driver.registrationRevision)
		require.False(t, driver.node.member(5))
		require.Nil(t, driver.opts.Routes[99], "不继承上次运行中没有持久化来源的引用")
		driver.opts.Routes[99] = &registrationRouteRef{address: "stale:9199", path: "/raft"}
		driver.close()
	}
}

func TestRaftRegistrationRoutes_UncommittedTailDoesNotCreateReferences(t *testing.T) {
	config := RaftConfig{GroupID: "uncommitted-routes", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-a:9101"}}}
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	command := memberRegistration(t, 0, config.Registration[0], RegisteredMember{ID: 3, Address: "node-c:9103"})
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}, {Index: 2, Term: 1, Data: data}}}))
	require.NoError(t, storage.Close())
	local := &registrationRouteRef{address: "node-a:9101", path: "/raft"}
	driver, err := NewRaftActor(RaftActorOptions{Path: path, Config: config, Routes: map[uint64]vivid.ActorRef{1: local}})
	require.NoError(t, err)
	ctx := &operationTestContext{system: &operationTestSystem{ActorSystem: &raftEntryTestSystem{}, box: &operationTestMailbox{replies: make(chan vivid.Envelop, 32)}, notifications: make(chan vivid.Message, 32)}, self: local, scheduler: new(electionTestScheduler)}
	created := 0
	captured := registrationRouteContext(ctx, func(address, path string) (vivid.ActorRef, error) {
		created++
		return &registrationRouteRef{address: address, path: path}, nil
	})
	driver.start(captured)
	defer driver.close()
	require.NoError(t, driver.available())
	require.Zero(t, created)
	require.Zero(t, driver.registrationRevision)
	require.Len(t, driver.opts.Routes, 1)
	require.Nil(t, driver.opts.Routes[3], "恢复不能把已落盘但未提交的登记当成联络依据")
}

func TestRaftRegistrationRoutes_RejectsRemovalAndRetainsOwnership(t *testing.T) {
	driver, ctx, _, _ := newOperationDriver(t)
	local := configureRegistrationRoutes(t, driver)
	var created *registrationRouteRef
	captured := registrationRouteContext(ctx, func(address, path string) (vivid.ActorRef, error) {
		created = &registrationRouteRef{address: address, path: path}
		return created, nil
	})
	command := memberRegistration(t, 0, driver.opts.Config.Registration[0], RegisteredMember{ID: 3, Address: "node-c:9103"})
	routes, err := driver.registrationRoutes(captured, command.Value)
	require.NoError(t, err)
	created.address = "changed:9103"
	require.Equal(t, "node-c:9103", routes[3].GetAddress(), "新引用不能借用构造方可变对象")
	require.Len(t, driver.opts.Routes, 1, "构造本身不发布")
	driver.opts.Routes = routes
	for _, target := range [][]RegisteredMember{
		{driver.opts.Config.Registration[0]},
		{driver.opts.Config.Registration[0], {ID: 3, Address: "different:9103"}},
	} {
		command := memberRegistration(t, 0, target...)
		_, err := driver.registrationRoutes(captured, command.Value)
		require.Error(t, err)
		require.Len(t, driver.opts.Routes, 2)
		require.Same(t, local, driver.opts.Routes[1])
	}
}

// BenchmarkRaftRegistrationRoutes 使用测试引用测量完整表构造与校验，不包含真实 Ref 解析、共识、WAL 或网络。
func BenchmarkRaftRegistrationRoutes(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			local := &registrationRouteRef{address: "node-a:9101", path: "/raft"}
			members := []RegisteredMember{{ID: 1, Address: local.address}}
			for id := 2; id <= count; id++ {
				members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
			}
			command := memberRegistration(b, 0, members...)
			driver := &RaftActor{opts: RaftActorOptions{Config: RaftConfig{NodeID: 1}, Routes: map[uint64]vivid.ActorRef{1: local}}}
			ctx := &raftOperationContext{system: &registrationRouteSystem{create: func(address, path string) (vivid.ActorRef, error) {
				return &registrationRouteRef{address: address, path: path}, nil
			}}}
			b.ReportAllocs()
			for b.Loop() {
				routes, err := driver.registrationRoutes(ctx, command.Value)
				if err != nil || len(routes) != count {
					b.Fatal(err)
				}
			}
		})
	}
}
