package actor

import (
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

type typedProviderFailureLogger struct {
	log.Logger
	failures chan error
}

func (l *typedProviderFailureLogger) Error(message string, args ...any) {
	if message != "restart process 'provide actor' failed" {
		return
	}
	for _, arg := range args {
		if attr, ok := arg.(slog.Attr); ok && attr.Key == "result" {
			if err, ok := attr.Value.Any().(error); ok {
				l.failures <- err
			}
		}
	}
}
func (l *typedProviderFailureLogger) With(...any) log.Logger      { return l }
func (l *typedProviderFailureLogger) WithGroup(string) log.Logger { return l }

type typedProviderFault struct{}

type typedProviderActor struct {
	generation int32
	ordinary   vivid.ActorProvider
	logger     log.Logger
	prelaunch  *atomic.Int32
	launched   chan vivid.ActorRef
}

func (a *typedProviderActor) FixedOptions(vivid.FixedOptionContext) []vivid.ActorOption {
	return []vivid.ActorOption{vivid.WithActorProvider(a.ordinary), vivid.WithActorLogger(a.logger)}
}
func (a *typedProviderActor) OnPrelaunch(vivid.PrelaunchContext) error {
	if a.prelaunch != nil {
		a.prelaunch.Add(1)
	}
	return nil
}
func (a *typedProviderActor) OnReceive(ctx vivid.ActorContext) {
	switch ctx.Message().(type) {
	case *vivid.OnLaunch:
		if a.launched != nil {
			a.launched <- ctx.Ref()
		}
	case typedProviderFault:
		ctx.Failed("virtual factory restart")
	case int:
		ctx.Reply(a.generation)
	}
}

func newTypedProviderSystem(t *testing.T, owned bool, provider virtualTestFactory) *System {
	t.Helper()
	s := NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()),
		withVirtualActorForTest("worker", provider),
		vivid.WithActorSystemVirtualActorOptions(vivid.VirtualActorOptions{IdleTimeout: time.Hour}),
		vivid.WithActorSystemSupervisionStrategy(vivid.OneForOneStrategy(vivid.SupervisionStrategyDecisionMakerFN(
			func(vivid.SupervisionContext) (vivid.SupervisionDecision, string) {
				return vivid.SupervisionDecisionRestart, "virtual factory restart"
			}))))
	if owned {
		config := clusterstore.RaftConfig{GroupID: "runtime", NodeID: 1, Voters: []uint64{1}}
		n := newRaftRuntimeConfiguration(t, false, nil, config)
		leader := n.leader(t, 1)
		owner, err := clusterstore.NewVirtualOwner("owner.example:9000")
		require.NoError(t, err)
		client, err := newVirtualOwnershipClient(n.systems[leader], config, n.refs, owner)
		require.NoError(t, err)
		require.NoError(t, s.virtualCoordinator.configureOwnership(client, 3*time.Second))
	}
	require.NoError(t, s.Start())
	t.Cleanup(func() { require.NoError(t, s.Stop(3*time.Second)) })
	return s
}

func TestTypedVirtualProvider_InitialErrorAndIndependentRetry(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "owned"}[owned], func(t *testing.T) {
			failure := errors.New("invalid typed virtual key")
			var calls, prelaunch atomic.Int32
			identities := make(chan virtualKey, 2)
			provider := virtualTestFactory(func(kind, name string) (vivid.Actor, error) {
				identities <- virtualKey{kind, name}
				actor := &typedProviderActor{generation: 2, logger: log.NewSilentLogger(), prelaunch: &prelaunch}
				if calls.Add(1) == 1 {
					// 即使同时返回有效 Actor，构造错误也必须阻止生命周期与业务执行。
					return actor, failure
				}
				return actor, nil
			})
			s := newTypedProviderSystem(t, owned, provider)
			ref := s.Cluster().VirtualRef("worker", "one")
			err := s.Ask(ref, 1, 3*time.Second).Wait()
			require.ErrorIs(t, err, vivid.ErrorActorSpawnFailed)
			require.ErrorIs(t, err, failure)
			require.Zero(t, prelaunch.Load())
			require.EqualValues(t, 1, calls.Load(), "失败构造不能自动重试")
			waitStateRetired(t, s)
			value, err := s.Ask(ref, 1, 3*time.Second).Result()
			require.NoError(t, err)
			require.EqualValues(t, 2, value)
			require.EqualValues(t, 2, calls.Load())
			require.EqualValues(t, 1, prelaunch.Load(), "直接创建业务 Actor，保留 Prelaunch 接口")
			for range 2 {
				require.Equal(t, virtualKey{"worker", "one"}, receiveRetryResult(t, identities))
			}
		})
	}
}

func TestTypedVirtualProvider_SupervisionErrorRetiresAndReactivates(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "owned"}[owned], func(t *testing.T) {
			failure := errors.New("typed virtual constructor unavailable")
			logger := &typedProviderFailureLogger{Logger: log.NewSilentLogger(), failures: make(chan error, 1)}
			var calls, ordinaryCalls atomic.Int32
			identities := make(chan virtualKey, 3)
			ordinary := vivid.ActorProviderFN(func() vivid.Actor {
				ordinaryCalls.Add(1)
				return vivid.ActorFN(virtualReply)
			})
			s := newTypedProviderSystem(t, owned, virtualTestFactory(func(kind, name string) (vivid.Actor, error) {
				identities <- virtualKey{kind, name}
				generation := calls.Add(1)
				if generation == 2 {
					return nil, failure
				}
				return &typedProviderActor{generation: generation, ordinary: ordinary, logger: logger}, nil
			}))
			ref := s.Cluster().VirtualRef("worker", "one")
			value, err := s.Ask(ref, 1, 3*time.Second).Result()
			require.NoError(t, err)
			require.EqualValues(t, 1, value)
			previous := waitVirtualMailbox(t, s, "one")
			s.Tell(ref, typedProviderFault{})
			err = receiveRetryResult(t, logger.failures)
			require.ErrorIs(t, err, vivid.ErrorActorSpawnFailed)
			require.ErrorIs(t, err, failure)
			waitStateRetired(t, s)
			require.EqualValues(t, 2, calls.Load())
			value, err = s.Ask(ref, 1, 3*time.Second).Result()
			require.NoError(t, err)
			require.EqualValues(t, 3, value)
			require.NotSame(t, previous, waitVirtualMailbox(t, s, "one"))
			require.Zero(t, ordinaryCalls.Load(), "固定选项中的普通 Provider 不能替代虚拟工厂")
			for range 3 {
				require.Equal(t, virtualKey{"worker", "one"}, receiveRetryResult(t, identities))
			}
		})
	}
}

func TestTypedVirtualProvider_OrdinaryFixedProviderStillWins(t *testing.T) {
	s := NewTestSystem(t, vivid.WithActorSystemLogger(log.NewSilentLogger()))
	t.Cleanup(func() { require.NoError(t, s.Stop(time.Second)) })
	launched := make(chan vivid.ActorRef, 2)
	var fixedCalls, suppliedCalls atomic.Int32
	fixed := vivid.ActorProviderFN(func() vivid.Actor {
		fixedCalls.Add(1)
		return &typedProviderActor{generation: 2, logger: log.NewSilentLogger(), launched: launched}
	})
	ref, err := s.ActorOf(&typedProviderActor{generation: 1, ordinary: fixed, logger: log.NewSilentLogger(), launched: launched},
		vivid.WithActorProvider(vivid.ActorProviderFN(func() vivid.Actor {
			suppliedCalls.Add(1)
			return vivid.ActorFN(virtualReply)
		})))
	require.NoError(t, err)
	receiveRetryResult(t, launched)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "ordinary provider precedence"})
	require.Same(t, ref, receiveRetryResult(t, launched))
	value, err := s.Ask(ref, 1, time.Second).Result()
	require.NoError(t, err)
	require.EqualValues(t, 2, value)
	require.EqualValues(t, 1, fixedCalls.Load())
	require.Zero(t, suppliedCalls.Load())
}

func TestTypedVirtualProvider_PanicPreservesCauseAndReactivation(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "owned"}[owned], func(t *testing.T) {
			failure := errors.New("constructor panic sentinel")
			logger := &typedProviderFailureLogger{Logger: log.NewSilentLogger(), failures: make(chan error, 1)}
			var calls atomic.Int32
			provider := virtualTestFactory(func(string, string) (vivid.Actor, error) {
				generation := calls.Add(1)
				if generation == 1 || generation == 3 {
					panic(failure)
				}
				return &typedProviderActor{generation: generation, logger: logger}, nil
			})
			s := newTypedProviderSystem(t, owned, provider)
			ref := s.Cluster().VirtualRef("worker", "one")
			err := s.Ask(ref, 1, 3*time.Second).Wait()
			require.ErrorIs(t, err, vivid.ErrorActorSpawnFailed)
			require.ErrorIs(t, err, failure)
			waitStateRetired(t, s)
			value, err := s.Ask(ref, 1, 3*time.Second).Result()
			require.NoError(t, err)
			require.EqualValues(t, 2, value)
			s.Tell(ref, typedProviderFault{})
			err = receiveRetryResult(t, logger.failures)
			require.ErrorIs(t, err, vivid.ErrorActorSpawnFailed)
			require.ErrorIs(t, err, failure)
			waitStateRetired(t, s)
			value, err = s.Ask(ref, 1, 3*time.Second).Result()
			require.NoError(t, err)
			require.EqualValues(t, 4, value)
			require.EqualValues(t, 4, calls.Load())
		})
	}
}
