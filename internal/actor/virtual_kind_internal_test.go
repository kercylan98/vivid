package actor

import (
	"encoding/base64"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

type typedRuntimeKey struct {
	tenant string
	player uint64
}

func typedRuntimeKind(t testing.TB) vivid.VirtualActorKind[typedRuntimeKey] {
	t.Helper()
	kind := vivid.NewVirtualActorKind("worker", vivid.VirtualActorKeyCodec[typedRuntimeKey]{
		Encode: func(key typedRuntimeKey) (string, error) {
			return base64.RawURLEncoding.EncodeToString([]byte(key.tenant)) + ":" + strconv.FormatUint(key.player, 10), nil
		},
		Decode: func(name string) (typedRuntimeKey, error) {
			tenant, player, ok := strings.Cut(name, ":")
			if !ok {
				return typedRuntimeKey{}, errors.New("missing player key separator")
			}
			decoded, err := base64.RawURLEncoding.Strict().DecodeString(tenant)
			if err != nil {
				return typedRuntimeKey{}, err
			}
			id, err := strconv.ParseUint(player, 10, 64)
			return typedRuntimeKey{tenant: string(decoded), player: id}, err
		},
	})
	require.NoError(t, kind.Validate())
	return kind
}

func TestVirtualKind_LocalIdentityAndOrdinaryContext(t *testing.T) {
	kind := typedRuntimeKind(t)
	key := typedRuntimeKey{tenant: "租户/a%:b", player: 42}
	var calls atomic.Int32
	option := vivid.WithActorSystemVirtualActor(kind, func(created typedRuntimeKey) (vivid.Actor, error) {
		calls.Add(1)
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if _, ok := ctx.Message().(int); !ok {
				return
			}
			actual, err := kind.Key(ctx)
			if err != nil {
				ctx.Reply(err)
				return
			}
			ctx.Reply([]typedRuntimeKey{created, actual})
		}), nil
	})
	s := NewTestSystem(t, option, vivid.WithActorSystemLogger(log.NewSilentLogger()))
	t.Cleanup(func() { require.NoError(t, s.Stop(time.Second)) })
	ref, err := kind.Ref(s.Cluster(), key)
	require.NoError(t, err)
	require.Zero(t, calls.Load(), "取得引用不会执行构造函数")
	for range 2 {
		value, err := s.Ask(ref, 1).Result()
		require.NoError(t, err)
		require.Equal(t, []typedRuntimeKey{key, key}, value)
	}
	require.EqualValues(t, 1, calls.Load())
	ordinary, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			_, err := kind.Key(ctx)
			ctx.Reply(err)
		}
	}))
	require.NoError(t, err)
	require.ErrorIs(t, s.Ask(ordinary, 1).Wait(), vivid.ErrorIllegalArgument)
}

type typedRuntimeObservation[K any] struct {
	key, contextKey, snapshotKey K
	activation                   vivid.VirtualActorActivation
	data, dependency, phase      string
	err                          error
}

type typedRuntimeActor[K any] struct {
	snapshotWorker
	key        K
	kind       vivid.VirtualActorKind[K]
	dependency string
	observed   chan typedRuntimeObservation[K]
}

func (a *typedRuntimeActor[K]) OnReceive(ctx vivid.ActorContext) {
	phase := "message"
	switch message := ctx.Message().(type) {
	case *vivid.OnLaunch:
		phase = "launch"
	case *Ref:
		if message.GetPath() == "/fault" {
			ctx.Failed("typed virtual restart")
			return
		}
		if message.GetPath() != "/read" {
			if err := a.save([]byte(message.GetPath())); err != nil {
				ctx.Reply(err)
				return
			}
			a.data = []byte(message.GetPath())
		}
	default:
		return
	}
	contextKey, err := a.kind.Key(ctx)
	activation, _ := ctx.VirtualActivation()
	snapshotKey, snapshotErr := activation.Key(a.kind)
	a.observed <- typedRuntimeObservation[K]{
		key: a.key, contextKey: contextKey, snapshotKey: snapshotKey, activation: activation,
		data: string(a.data), dependency: a.dependency, phase: phase, err: errors.Join(err, snapshotErr),
	}
	if phase == "message" {
		ctx.Reply(ctx.Ref())
	}
}

func TestVirtualKind_TCPStateRestoreSupervisionAndPassivation(t *testing.T) {
	hostKind, callerKind := typedRuntimeKind(t), typedRuntimeKind(t)
	key := typedRuntimeKey{tenant: "租户/a%:b", player: 42}
	testVirtualKindTCPLifecycle(t, hostKind, callerKind, key, key)
}

type defaultRuntimeKey struct {
	Tenant string
	Player uint64
	Counts map[string]int64
	Slots  []uint16
}

func TestVirtualKind_DefaultCompositeKeyTCPStateRestoreSupervisionAndPassivation(t *testing.T) {
	// 调用方与宿主独立创建默认描述符，不依赖共享的 Codec 实例或消息注册。
	hostKind := vivid.NewVirtualActorKind[defaultRuntimeKey]("worker")
	callerKind := vivid.NewVirtualActorKind[defaultRuntimeKey]("worker")
	key := defaultRuntimeKey{Tenant: "租户/a%:b", Player: 42,
		Counts: map[string]int64{"region/z": 7, "region/a": -3, "机房/零": 0}, Slots: []uint16{1, 8, 65535}}
	reordered := defaultRuntimeKey{Tenant: key.Tenant, Player: key.Player, Counts: make(map[string]int64), Slots: []uint16{1, 8, 65535}}
	reordered.Counts["机房/零"], reordered.Counts["region/a"], reordered.Counts["region/z"] = 0, -3, 7
	nilCollections := defaultRuntimeKey{Tenant: "empty", Player: 7}
	emptyCollections := defaultRuntimeKey{Tenant: "empty", Player: 7, Counts: map[string]int64{}, Slots: []uint16{}}
	testVirtualKindTCPLifecycle(t, hostKind, callerKind, key, reordered, [2]defaultRuntimeKey{nilCollections, emptyCollections})
}

// 复用真实 TCP、WAL、状态恢复与原生监督链，默认与显式身份 Codec 经过相同生命周期。
func testVirtualKindTCPLifecycle[K any](t *testing.T, hostKind, callerKind vivid.VirtualActorKind[K], key, equivalent K, aliases ...[2]K) {
	t.Helper()
	require.NoError(t, hostKind.Validate())
	require.NoError(t, callerKind.Validate())
	observed := make(chan typedRuntimeObservation[K], 16)
	var calls atomic.Int32
	option := vivid.WithActorSystemVirtualActor(hostKind, func(key K) (*typedRuntimeActor[K], error) {
		calls.Add(1)
		return &typedRuntimeActor[K]{key: key, kind: hostKind, dependency: "host-local-config", observed: observed}, nil
	})
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "typed-node.wal"), address)
	owner := publicVirtualSystem(t, address, option, testCoordinationOption(o),
		testVirtualRoutingOption(virtualClusterTestOptions{GossipInterval: 50 * time.Millisecond}),
		vivid.WithActorSystemVirtualActorOptions(vivid.VirtualActorOptions{IdleTimeout: time.Hour}),
		vivid.WithActorSystemSupervisionStrategy(vivid.OneForOneStrategy(vivid.SupervisionStrategyDecisionMakerFN(
			func(vivid.SupervisionContext) (vivid.SupervisionDecision, string) {
				return vivid.SupervisionDecisionRestart, "typed virtual restart"
			}))))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{callerKind.Kind(): address}, GossipInterval: 50 * time.Millisecond,
	}))
	waitVirtualControlReady(t, owner, caller)
	ref, err := callerKind.Ref(caller.Cluster(), key)
	require.NoError(t, err)
	equivalentRef, err := callerKind.Ref(caller.Cluster(), equivalent)
	require.NoError(t, err)
	require.True(t, ref.Equals(equivalentRef), "相同字段与 map 内容不随插入顺序改变逻辑身份")
	for _, pair := range aliases {
		first, err := callerKind.Ref(caller.Cluster(), pair[0])
		require.NoError(t, err)
		second, err := callerKind.Ref(caller.Cluster(), pair[1])
		require.NoError(t, err)
		require.True(t, first.Equals(second), "nil 与空集合属于同一规范身份")
	}
	require.Zero(t, calls.Load(), "构造引用不激活 Actor")
	require.Empty(t, caller.options.VirtualActors, "纯调用方无须注册工厂或宿主依赖")
	require.True(t, ref.Equals(caller.Cluster().VirtualRef(hostKind.Kind(), ref.GetPath())))
	check := func(phase, data string) vivid.VirtualActorActivation {
		t.Helper()
		actual := receiveRetryResult(t, observed)
		require.NoError(t, actual.err)
		require.Equal(t, key, actual.key)
		require.Equal(t, key, actual.contextKey)
		require.Equal(t, key, actual.snapshotKey)
		require.Equal(t, "host-local-config", actual.dependency)
		require.Equal(t, data, actual.data)
		require.Equal(t, phase, actual.phase)
		require.Positive(t, actual.activation.Generation)
		return actual.activation
	}
	invoke := func(path string) vivid.ActorRef {
		t.Helper()
		message, err := NewRef(caller.Ref().GetAddress(), path)
		require.NoError(t, err)
		value, err := caller.Ask(ref, message, 3*time.Second).Result()
		require.NoError(t, err)
		return value.(vivid.ActorRef)
	}
	firstRef := invoke("/first")
	first := check("launch", "")
	require.Equal(t, first, check("message", "/first"))
	// 独立编码的等价 Key 命中同一实例，并读取真实已提交状态。
	ref = equivalentRef
	require.True(t, firstRef.Equals(invoke("/read")))
	require.Equal(t, first, check("message", "/first"))
	// 真实业务失败由监督策略触发重启，类型化工厂仍返回原始 StatefulVirtualActor。
	fault, err := NewRef(caller.Ref().GetAddress(), "/fault")
	require.NoError(t, err)
	caller.Tell(ref, fault)
	require.Equal(t, first, check("launch", "/first"))
	require.True(t, firstRef.Equals(invoke("/read")))
	require.Equal(t, first, check("message", "/first"))
	expireVirtualMailbox(waitVirtualMailbox(t, owner, ref.GetPath()))
	waitStateRetired(t, owner)
	secondRef := invoke("/second")
	second := check("launch", "/first")
	require.Greater(t, second.Generation, first.Generation)
	require.Equal(t, first.Group, second.Group)
	require.False(t, firstRef.Equals(secondRef))
	require.Equal(t, second, check("message", "/second"))
	invoke("/read")
	check("message", "/second")
	require.EqualValues(t, 3, calls.Load(), "首次、监督重启、钝化后激活各解码并创建一次")
}
